package networking

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os/exec"
	"strings"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/origin/test/extended/kubevirt"
	exutil "github.com/openshift/origin/test/extended/util"
	"github.com/openshift/origin/test/extended/util/image"

	kapiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	e2e "k8s.io/kubernetes/test/e2e/framework"
	frameworkpod "k8s.io/kubernetes/test/e2e/framework/pod"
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
	noegFwf := noegFwoc.KubeFramework()
	g.It("egressFirewall should have no impact outside its namespace", func(ctx g.SpecContext) {
		clientNode, serverNode, err := findAppropriateNodes(egFwf, DIFFERENT_NODE)
		expectNoError(err, "select nodes for the EgressFirewall fixture")
		makeNamespaceScheduleToAllNodes(egFwf)
		makeNamespaceScheduleToAllNodes(noegFwf)

		g.By("starting an HTTP fixture on another node's host network")
		network, err := egFwoc.AdminConfigClient().ConfigV1().Networks().Get(ctx, "cluster", metav1.GetOptions{})
		expectNoError(err, "read pod and service networks for the EgressFirewall fixture")
		destination, err := egressFirewallNodeAddress(serverNode, network)
		expectNoError(err)
		port := 9900 + rand.IntN(100)
		url := fmt.Sprintf("http://%s/", net.JoinHostPort(destination.Addr().String(), fmt.Sprint(port)))
		response := egFwf.Namespace.Name
		server, err := egFwf.ClientSet.CoreV1().Pods(egFwf.Namespace.Name).Create(ctx, &kapiv1.Pod{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "egress-firewall-server-"},
			Spec: kapiv1.PodSpec{
				HostNetwork:                  true,
				AutomountServiceAccountToken: ptr.To(false),
				RestartPolicy:                kapiv1.RestartPolicyNever,
				Affinity: &kapiv1.Affinity{NodeAffinity: &kapiv1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &kapiv1.NodeSelector{
						NodeSelectorTerms: []kapiv1.NodeSelectorTerm{{
							MatchFields: []kapiv1.NodeSelectorRequirement{{
								Key: "metadata.name", Operator: kapiv1.NodeSelectorOpIn, Values: []string{serverNode.Name},
							}},
						}},
					},
				}},
				Containers: []kapiv1.Container{{
					Name:  "http",
					Image: image.LocationFor(egressFWTestImage),
					// Route every request to a fixed response with the fixture identity.
					Command: []string{"/agnhost", "netexec", fmt.Sprintf("--http-port=%d", port),
						"--udp-port=-1", "--http-override=/echo?msg=" + response},
					Ports: []kapiv1.ContainerPort{{ContainerPort: int32(port), HostPort: int32(port)}},
					ReadinessProbe: &kapiv1.Probe{ProbeHandler: kapiv1.ProbeHandler{
						HTTPGet: &kapiv1.HTTPGetAction{Host: destination.Addr().String(), Port: intstr.FromInt(port)},
					}},
				}},
			},
		}, metav1.CreateOptions{})
		expectNoError(err, "create HTTP fixture at %s on node %s", url, serverNode.Name)
		err = frameworkpod.WaitTimeoutForPodReadyInNamespace(ctx, egFwf.ClientSet, server.Name, server.Namespace, podStartTimeout)
		expectNoError(err, "HTTP fixture %s/%s at %s on node %s did not become ready", server.Namespace, server.Name, url, serverNode.Name)

		const client = "egress-firewall-client"
		g.By(fmt.Sprintf("starting both clients on node %s", clientNode.Name))
		for _, f := range []*e2e.Framework{egFwf, noegFwf} {
			expectNoError(launchTestEgressFwPod(f, clientNode.Name, client), "create fixture client in %s for %s", f.Namespace.Name, url)
			err := frameworkpod.WaitTimeoutForPodReadyInNamespace(ctx, f.ClientSet, client, f.Namespace.Name, podStartTimeout)
			expectNoError(err, "fixture client %s/%s for %s did not become ready", f.Namespace.Name, client, url)
		}
		g.By(fmt.Sprintf("checking baseline connectivity from both namespaces to %s", url))
		for _, cli := range []*exutil.CLI{egFwoc, noegFwoc} {
			o.Eventually(ctx, func(ctx context.Context) error {
				return checkEgressFirewallFixture(ctx, cli, client, url, response, false)
			}).WithTimeout(30*time.Second).WithPolling(time.Second).Should(o.Succeed(), "EgressFirewall fixture baseline failed in %s", cli.Namespace())
		}

		g.By(fmt.Sprintf("denying %s in namespace %s", destination, egFwoc.Namespace()))
		admin := egFwoc.AsAdmin()
		manifest := fmt.Sprintf(`apiVersion: k8s.ovn.org/v1
kind: EgressFirewall
metadata:
  name: default
spec:
  egress:
  - type: Deny
    to:
      cidrSelector: %s
`, destination)
		createCtx, cancelCreate := context.WithTimeout(ctx, 30*time.Second)
		err = admin.Run("create").WithContext(createCtx).Args("-f", "-").InputString(manifest).Execute()
		cancelCreate()
		expectNoError(err, "create destination-specific EgressFirewall")
		statusCtx, cancelStatus := context.WithTimeout(ctx, 30*time.Second)
		defer cancelStatus()
		o.Eventually(statusCtx, func(ctx context.Context) (string, error) {
			status, _, err := admin.Run("get").WithContext(ctx).Args("egressfirewall", "default", "-o", "jsonpath={.status.status}").Outputs()
			return status, err
		}).WithPolling(time.Second).Should(o.Equal("EgressFirewall Rules applied"))

		g.By("checking that the firewall blocks the target namespace only")
		o.Eventually(ctx, func(ctx context.Context) error {
			return checkEgressFirewallFixture(ctx, egFwoc, client, url, response, true)
		}).WithTimeout(30*time.Second).WithPolling(time.Second).MustPassRepeatedly(2).Should(o.Succeed(), "EgressFirewall did not block %s in %s", url, egFwoc.Namespace())
		expectNoError(checkEgressFirewallFixture(ctx, noegFwoc, client, url, response, false), "control namespace lost access after applying EgressFirewall")
	})
})

// Use the node's primary network instead of a pod IP or a Service. With the
// clients on a different node, the connection must leave their pod network.
func egressFirewallNodeAddress(node *kapiv1.Node, network *configv1.Network) (netip.Prefix, error) {
	var podNetworks, serviceNetworks []netip.Prefix
	for _, entry := range network.Status.ClusterNetwork {
		prefix, err := netip.ParsePrefix(entry.CIDR)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid pod network for the EgressFirewall fixture: %w", err)
		}
		podNetworks = append(podNetworks, prefix)
	}
	for _, cidr := range network.Status.ServiceNetwork {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid service network for the EgressFirewall fixture: %w", err)
		}
		serviceNetworks = append(serviceNetworks, prefix)
	}
	if len(podNetworks) == 0 || len(serviceNetworks) == 0 {
		return netip.Prefix{}, fmt.Errorf("cannot validate an EgressFirewall fixture address on node %s: pod or service CIDRs missing from Network/cluster status", node.Name)
	}
	for _, candidate := range node.Status.Addresses {
		addr, err := netip.ParseAddr(candidate.Address)
		if candidate.Type != kapiv1.NodeInternalIP || err != nil || addr.BitLen() != podNetworks[0].Addr().BitLen() {
			continue
		}
		for _, prefix := range append(podNetworks, serviceNetworks...) {
			if prefix.Contains(addr) {
				return netip.Prefix{}, fmt.Errorf("EgressFirewall fixture address %s on node %s overlaps cluster CIDR %s", addr, node.Name, prefix)
			}
		}
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	}
	return netip.Prefix{}, fmt.Errorf("no InternalIP on node %s matches the primary pod network %s", node.Name, podNetworks[0])
}

func checkEgressFirewallFixture(ctx context.Context, cli *exutil.CLI, pod, url, response string, wantBlocked bool) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stdout, stderr, err := cli.Run("exec").WithContext(ctx).Args(pod, "--", "curl",
		"-q", "--noproxy", "*", "--globoff", "--silent", "--show-error", "--fail",
		"--connect-timeout", "3", "--max-time", "5", "--write-out", "\n%{num_connects}", url).Outputs()
	if !wantBlocked && err == nil && stdout == response+"\n1" {
		return nil
	}
	// OVN drops denied traffic. Require a connect timeout before any TCP
	// connection was made so a stalled server or an exec failure cannot pass.
	var exitErr *exec.ExitError
	if wantBlocked && errors.As(err, &exitErr) && exitErr.ExitCode() == 28 && stdout == "0" {
		return nil
	}
	return fmt.Errorf("probe from %s/%s to %s (expected response %q, blocked=%t): stdout=%q, stderr=%q, error=%v",
		cli.Namespace(), pod, url, response, wantBlocked, stdout, stderr, err)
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
	contName := fmt.Sprintf("%s-container", podName)
	pod := &kapiv1.Pod{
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
			NodeName:      nodeName,
			RestartPolicy: kapiv1.RestartPolicyNever,
		},
	}
	_, err := f.ClientSet.CoreV1().Pods(f.Namespace.Name).Create(context.Background(), pod, metav1.CreateOptions{})
	return err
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
