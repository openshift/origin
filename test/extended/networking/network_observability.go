package networking

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	applyconfigv1 "github.com/openshift/client-go/config/applyconfigurations/config/v1"
	exutil "github.com/openshift/origin/test/extended/util"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
)

const (
	defaultNetobservOperatorNamespace = "netobserv-operator"
	defaultNetobservNamespace         = "netobserv"
	// The eBPF agent runs in a dedicated privileged namespace whose name is the
	// FlowCollector namespace plus this suffix.
	netobservPrivilegedNSSuffix = "-privileged"

	netobservClusterExtensionName = "netobserv-operator"
	netobservControllerManager    = "netobserv-controller-manager"
	flowCollectorName             = "cluster"
	netobservFieldManager         = "netobserv-policy-e2e"
	flpLabelSelector              = "app=flowlogs-pipeline"
)

type flowCollectorCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

// netobservNamespaces holds the namespaces NetObserv is deployed into. They are
// user configurable (ClusterExtension.spec.namespace and
// FlowCollector.spec.namespace), so they are discovered from the cluster rather
// than hardcoded.
type netobservNamespaces struct {
	operator   string
	components string
	privileged string
}

// detectNetobservNamespaces resolves the NetObserv namespaces from the cluster,
// falling back to the defaults when NetObserv is not (yet) installed.
func detectNetobservNamespaces(ctx context.Context, oc *exutil.CLI) netobservNamespaces {
	ns := netobservNamespaces{
		operator:   detectNetobservOperatorNamespace(ctx, oc),
		components: detectNetobservComponentsNamespace(ctx, oc),
	}
	ns.privileged = ns.components + netobservPrivilegedNSSuffix
	return ns
}

func detectNetobservOperatorNamespace(ctx context.Context, oc *exutil.CLI) string {
	// The ClusterExtension records the namespace the operator was installed into.
	output, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
		"clusterextension", netobservClusterExtensionName, "-o=jsonpath={.spec.namespace}",
	).Output()
	if err == nil {
		if name := strings.TrimSpace(output); name != "" {
			return name
		}
	}

	// Otherwise locate the controller-manager deployment wherever it lives.
	deployments, err := oc.AdminKubeClient().AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: "metadata.name=" + netobservControllerManager,
	})
	if err == nil && len(deployments.Items) > 0 {
		return deployments.Items[0].Namespace
	}

	return defaultNetobservOperatorNamespace
}

func detectNetobservComponentsNamespace(ctx context.Context, oc *exutil.CLI) string {
	// FlowCollector.spec.namespace drives where the pipeline components land.
	output, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
		"flowcollector", flowCollectorName, "-o=jsonpath={.spec.namespace}",
	).Output()
	if err == nil {
		if name := strings.TrimSpace(output); name != "" {
			return name
		}
	}
	return defaultNetobservNamespace
}

var _ = g.Describe("[sig-network][OCPFeatureGate:NetworkObservabilityInstall][Feature:NetObserv]", func() {
	oc := exutil.NewCLIWithoutNamespace("netobserv-e2e")

	g.It("Network Observability should not be auto-deployed on single node clusters", func(ctx context.Context) {
		isSingleNode, err := exutil.IsSingleNode(ctx, oc.AdminConfigClient())
		o.Expect(err).NotTo(o.HaveOccurred())
		if !isSingleNode {
			g.Skip("test only applies to single node clusters")
		}

		g.By("checking that no Network Observability pods are running on SNO")
		ns := detectNetobservNamespaces(ctx, oc)
		pods, err := oc.AdminKubeClient().CoreV1().Pods(ns.components).List(ctx, metav1.ListOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to list pods in %s", ns.components)
		}
		o.Expect(pods.Items).To(o.BeEmpty(),
			"Network Observability should not have any pods running on single node clusters")
	})

	// These checks require NetObserv to be installed from the default operator catalog.
	g.Context("health checks [Skipped:Disconnected]", func() {
		var ns netobservNamespaces

		g.BeforeEach(func(ctx context.Context) {
			isSingleNode, err := exutil.IsSingleNode(ctx, oc.AdminConfigClient())
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to determine cluster topology")
			if isSingleNode {
				g.Skip("NetObserv is not expected on single node clusters")
			}

			isMicroShift, err := exutil.IsMicroShiftCluster(oc.AdminKubeClient())
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to determine if cluster is MicroShift")
			if isMicroShift {
				g.Skip("FlowCollector API group should not be available on MicroShift clusters")
			}

			ns = detectNetobservNamespaces(ctx, oc)
			framework.Logf("Using NetObserv namespaces: operator=%s, components=%s, privileged=%s",
				ns.operator, ns.components, ns.privileged)
		})

		g.It("Network Observability should have FlowCollector CR in Ready state", func(ctx context.Context) {
			g.By("verifying operator namespace exists")
			_, err := oc.AdminKubeClient().CoreV1().Namespaces().Get(ctx, ns.operator, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(),
				"Network observability operator namespace %q must exist", ns.operator)

			g.By("checking FlowCollector CR has Ready status")
			output, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"flowcollector", flowCollectorName,
				"-o=jsonpath={.status.conditions}",
			).Output()
			o.Expect(err).NotTo(o.HaveOccurred(), "FlowCollector CR %q should exist", flowCollectorName)

			var conditions []flowCollectorCondition
			err = json.Unmarshal([]byte(output), &conditions)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse FlowCollector conditions")

			ready := false
			for _, c := range conditions {
				if c.Type == "Ready" && c.Status == "True" {
					ready = true
					break
				}
			}
			o.Expect(ready).To(o.BeTrue(), "FlowCollector should have Ready=True condition")
		})

		g.It("Network Observability should have operator pod running", func(ctx context.Context) {
			pods, err := oc.AdminKubeClient().CoreV1().Pods(ns.operator).List(ctx, metav1.ListOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to list pods in %s", ns.operator)
			o.Expect(pods.Items).NotTo(o.BeEmpty(), "expected at least one pod in %s", ns.operator)

			found := false
			for _, pod := range pods.Items {
				if strings.Contains(pod.Name, netobservControllerManager) {
					o.Expect(string(pod.Status.Phase)).To(o.Equal("Running"),
						"netobserv-controller-manager pod should be Running, got %s", pod.Status.Phase)
					found = true
					break
				}
			}
			o.Expect(found).To(o.BeTrue(), "netobserv-controller-manager pod not found in %s", ns.operator)
		})

		g.It("Network Observability should not have excessive errors in operator logs", func(ctx context.Context) {
			logOutput, err := oc.AsAdmin().WithoutNamespace().Run("logs").Args(
				"-n", ns.operator,
				fmt.Sprintf("deployment/%s", netobservControllerManager),
				"--tail=50",
			).Output()
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to fetch operator logs")

			errorCount := 0
			var errorLines []string
			for _, line := range strings.Split(logOutput, "\n") {
				if strings.Contains(line, "\"level\":\"error\"") || strings.Contains(line, "level=error") {
					errorCount++
					errorLines = append(errorLines, line)
				}
			}
			o.Expect(errorCount).To(o.BeNumerically("<=", 5),
				"found %d error-level log entries in the last 50 operator log lines (threshold: 5):\n%s",
				errorCount, strings.Join(errorLines, "\n"))
		})

		g.It("Network Observability should have Prometheus scraping non-zero NetObserv metrics", func(ctx context.Context) {
			g.By("checking ServiceMonitors exist")
			smCount, err := countResources(oc, "servicemonitor", ns.components)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to list ServiceMonitors in %s", ns.components)
			o.Expect(smCount).To(o.BeNumerically(">", 0),
				"expected at least one ServiceMonitor in %s", ns.components)
			framework.Logf("Found %d ServiceMonitor(s) in %s", smCount, ns.components)

			smPrivCount, err := countResources(oc, "servicemonitor", ns.privileged)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to list ServiceMonitors in %s", ns.privileged)
			o.Expect(smPrivCount).To(o.BeNumerically(">", 0),
				"expected at least one ServiceMonitor in %s", ns.privileged)
			framework.Logf("Found %d ServiceMonitor(s) in %s", smPrivCount, ns.privileged)

			g.By("checking alert rules are deployed")
			rulesCount, err := countResources(oc, "prometheusrules", ns.components)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to list PrometheusRules in %s", ns.components)
			o.Expect(rulesCount).To(o.BeNumerically(">", 0),
				"expected at least one PrometheusRule in %s", ns.components)
			framework.Logf("Found %d PrometheusRule(s) in %s", rulesCount, ns.components)

			g.By("querying Prometheus for non-zero flow metrics")
			promPods, err := oc.AdminKubeClient().CoreV1().Pods("openshift-monitoring").List(ctx, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/name=prometheus",
			})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to list Prometheus pods in openshift-monitoring")
			o.Expect(promPods.Items).NotTo(o.BeEmpty(), "expected at least one Prometheus pod in openshift-monitoring")
			promPodName := promPods.Items[0].Name

			o.Eventually(func() bool {
				promOutput, err := oc.AsAdmin().WithoutNamespace().Run("exec").Args(
					"-n", "openshift-monitoring",
					promPodName, "-c", "prometheus", "--",
					"curl", "-s",
					"http://localhost:9090/api/v1/query?query=netobserv_ingest_flows_processed",
				).Output()
				if err != nil {
					framework.Logf("failed to query Prometheus API")
					return false
				}

				type promResult struct {
					Data struct {
						Result []struct {
							Value []json.RawMessage `json:"value"`
						} `json:"result"`
					} `json:"data"`
				}
				var result promResult
				if err := json.Unmarshal([]byte(promOutput), &result); err != nil {
					framework.Logf("failed to parse Prometheus response")
					return false
				}
				if len(result.Data.Result) == 0 {
					framework.Logf("Prometheus netobserv_ingest_flows_processed: no results yet")
					return false
				}
				for _, r := range result.Data.Result {
					if len(r.Value) >= 2 {
						var valStr string
						if err := json.Unmarshal(r.Value[1], &valStr); err != nil {
							continue
						}
						val, err := strconv.ParseFloat(valStr, 64)
						if err != nil {
							continue
						}
						if val > 0 {
							framework.Logf("Prometheus netobserv_ingest_flows_processed sample value: %v", val)
							return true
						}
					}
				}
				framework.Logf("Prometheus netobserv_ingest_flows_processed: all sample values are zero")
				return false
			}, 5*time.Minute, 15*time.Second).Should(o.BeTrue(),
				"Prometheus should have non-zero netobserv_ingest_flows_processed results")
		})
	})
})

func countResources(oc *exutil.CLI, resource, namespace string) (int, error) {
	output, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
		resource, "-n", namespace,
		"-o=jsonpath={.items[*].metadata.name}",
	).Output()
	if err != nil {
		return 0, err
	}
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return 0, nil
	}
	return len(strings.Fields(trimmed)), nil
}

func uninstallNetObserv(ctx context.Context, oc *exutil.CLI, ns netobservNamespaces) {
	client := oc.AdminKubeClient()

	g.By("removing FlowCollector CR")
	fcOutput, fcErr := oc.AsAdmin().WithoutNamespace().Run("delete").Args(
		"flowcollector", flowCollectorName, "--ignore-not-found",
	).Output()
	if fcErr != nil {
		framework.Logf("warning: failed to delete FlowCollector %s: %v (output: %s)", flowCollectorName, fcErr, fcOutput)
	}

	g.By("removing NetObserv ClusterExtension")
	ceOutput, ceErr := oc.AsAdmin().WithoutNamespace().Run("delete").Args(
		"clusterextension", netobservClusterExtensionName, "--ignore-not-found", "--wait=true", "--timeout=2m",
	).Output()
	if ceErr != nil {
		framework.Logf("warning: failed to delete ClusterExtension %s: %v (output: %s)", netobservClusterExtensionName, ceErr, ceOutput)
	}

	g.By("waiting for Network Observability pods to terminate")
	o.Eventually(func() bool {
		pods, err := client.CoreV1().Pods(ns.components).List(ctx, metav1.ListOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true
			}
			return false
		}
		return len(pods.Items) == 0
	}, 3*time.Minute, 10*time.Second).Should(o.BeTrue(),
		"Network Observability pods should terminate after uninstall")

	g.By("waiting for eBPF agent pods to terminate")
	o.Eventually(func() bool {
		pods, err := client.CoreV1().Pods(ns.privileged).List(ctx, metav1.ListOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true
			}
			return false
		}
		return len(pods.Items) == 0
	}, 3*time.Minute, 10*time.Second).Should(o.BeTrue(),
		"eBPF agent pods should terminate after uninstall")
}

func verifyNetObservNotInstalled(ctx context.Context, oc *exutil.CLI, ns netobservNamespaces) {
	client := oc.AdminKubeClient()

	g.By("confirming operator stays absent")
	o.Consistently(func() bool {
		pods, err := client.CoreV1().Pods(ns.operator).List(ctx, metav1.ListOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true
			}
			framework.Logf("failed to list pods in %s: %v", ns.operator, err)
			return false
		}
		for _, pod := range pods.Items {
			if strings.Contains(pod.Name, netobservControllerManager) && pod.Status.Phase == "Running" {
				framework.Logf("unexpected running controller-manager pod: %s", pod.Name)
				return false
			}
		}
		flpPods, err := client.CoreV1().Pods(ns.components).List(ctx, metav1.ListOptions{
			LabelSelector: flpLabelSelector,
		})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true
			}
			framework.Logf("failed to list FLP pods in %s: %v", ns.components, err)
			return false
		}
		if len(flpPods.Items) > 0 {
			framework.Logf("unexpected FLP pods found: %d", len(flpPods.Items))
			return false
		}
		return true
	}, 3*time.Minute, 30*time.Second).Should(o.BeTrue(),
		"NetObserv should remain uninstalled with NoAction policy")
}

// verifyNetObservHealthy waits for NetObserv to come up and returns the
// namespaces it was deployed into. Detection is re-run on every poll because the
// namespaces only become discoverable as the install progresses.
func verifyNetObservHealthy(ctx context.Context, oc *exutil.CLI) netobservNamespaces {
	client := oc.AdminKubeClient()
	var ns netobservNamespaces

	g.By("checking operator namespace exists")
	o.Eventually(func() error {
		ns = detectNetobservNamespaces(ctx, oc)
		_, err := client.CoreV1().Namespaces().Get(ctx, ns.operator, metav1.GetOptions{})
		return err
	}, 5*time.Minute, 15*time.Second).Should(o.Succeed(),
		"the NetObserv operator namespace should exist")

	g.By("checking operator pod is running")
	o.Eventually(func() bool {
		ns = detectNetobservNamespaces(ctx, oc)
		pods, err := client.CoreV1().Pods(ns.operator).List(ctx, metav1.ListOptions{})
		if err != nil || len(pods.Items) == 0 {
			return false
		}
		for _, pod := range pods.Items {
			if strings.Contains(pod.Name, netobservControllerManager) && pod.Status.Phase == "Running" {
				return true
			}
		}
		return false
	}, 5*time.Minute, 15*time.Second).Should(o.BeTrue(),
		"netobserv-controller-manager should be Running")

	g.By("checking FLP pods are running")
	o.Eventually(func() bool {
		ns = detectNetobservNamespaces(ctx, oc)
		flpPods, err := client.CoreV1().Pods(ns.components).List(ctx, metav1.ListOptions{
			LabelSelector: flpLabelSelector,
		})
		if err != nil || len(flpPods.Items) == 0 {
			return false
		}
		for _, pod := range flpPods.Items {
			if pod.Status.Phase != "Running" {
				return false
			}
		}
		return true
	}, 5*time.Minute, 15*time.Second).Should(o.BeTrue(),
		"FLP pods should be Running")

	framework.Logf("Using NetObserv namespaces: operator=%s, components=%s, privileged=%s",
		ns.operator, ns.components, ns.privileged)
	return ns
}

// This policy test requires NetObserv to be installed from the default operator catalog.
var _ = g.Describe("[sig-network][OCPFeatureGate:NetworkObservabilityInstall][Feature:NetObserv][Serial][Disruptive][Skipped:Disconnected]", g.Ordered, func() {
	oc := exutil.NewCLIWithoutNamespace("netobserv-policy-e2e")

	g.BeforeAll(func(ctx context.Context) {
		isSingleNode, err := exutil.IsSingleNode(ctx, oc.AdminConfigClient())
		o.Expect(err).NotTo(o.HaveOccurred())
		if isSingleNode {
			g.Skip("NetObserv is not expected on single node clusters")
		}

		isMicroShift, err := exutil.IsMicroShiftCluster(oc.AdminKubeClient())
		o.Expect(err).NotTo(o.HaveOccurred())
		if isMicroShift {
			g.Skip("FlowCollector API group should not be available on MicroShift clusters")
		}
	})

	g.It("Network Observability should have NetObserv installed and healthy with InstallAndEnable policy", func(ctx context.Context) {
		g.By("setting networkObservability.installationPolicy to InstallAndEnable")
		netConfigApply := applyconfigv1.Network(clusterConfig).WithSpec(
			applyconfigv1.NetworkSpec().WithNetworkObservability(
				applyconfigv1.NetworkObservabilitySpec().WithInstallationPolicy(
					configv1.NetworkObservabilityInstallAndEnable,
				),
			),
		)
		_, err := oc.AdminConfigClient().ConfigV1().Networks().Apply(ctx, netConfigApply,
			metav1.ApplyOptions{FieldManager: netobservFieldManager, Force: true})
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("verifying NetObserv is healthy with InstallAndEnable policy")
		ns := verifyNetObservHealthy(ctx, oc)

		g.By("manually uninstalling NetObserv operator")
		uninstallNetObserv(ctx, oc, ns)

		g.By("verifying NetObserv does NOT get reinstalled")
		verifyNetObservNotInstalled(ctx, oc, ns)
	})
})
