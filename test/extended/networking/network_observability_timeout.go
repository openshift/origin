package networking

import (
	"context"
	"fmt"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	exutil "github.com/openshift/origin/test/extended/util"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/kubernetes/test/e2e/framework"
)

// CNO condition type changed between OCP versions:
// 5.0: NetworkObservabilityDeployed with reasons InstallationInProgress, DeploymentTimedOut, DeploymentComplete
// 5.1+: NetworkObservabilityInstalledByCNO with reasons InstallingOperator, OperatorInstallFailed, Installed
var netobservConditionTypes = []string{"NetworkObservabilityDeployed", "NetworkObservabilityInstalledByCNO"}

// This test requires a preinstalled NetObserv operator and manipulates the default catalog.
var _ = g.Describe("[sig-network][OCPFeatureGate:NetworkObservabilityInstall][Feature:NetObserv][Serial][Suite:openshift/conformance/serial]", g.Serial, func() {
	oc := exutil.NewCLIWithoutNamespace("netobserv-timeout-e2e")

	g.BeforeEach(func(ctx context.Context) {
		// Read Infrastructure directly: exutil.IsHypershift reports false on read errors.
		infra, err := oc.AdminConfigClient().ConfigV1().Infrastructures().Get(ctx, "cluster", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		if infra.Status.ControlPlaneTopology == configv1.ExternalTopologyMode {
			g.Skip("on HyperShift the Network config is owned by the HostedCluster and direct updates are rejected by the config ValidatingAdmissionPolicy")
		}

		// CNO starts the timeout at the later of cluster availability and the attempt.
		cv, err := oc.AdminConfigClient().ConfigV1().ClusterVersions().Get(ctx, "version", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		availableLongEnough := false
		for _, condition := range cv.Status.Conditions {
			if condition.Type == configv1.OperatorAvailable && condition.Status == configv1.ConditionTrue {
				availableLongEnough = condition.LastTransitionTime.Before(&metav1.Time{Time: time.Now().Add(-21 * time.Minute)})
			}
		}
		if !availableLongEnough {
			g.Skip("cluster must have been available for 21 minutes to accelerate the installation timeout")
		}

		network, err := oc.AdminConfigClient().ConfigV1().Networks().Get(ctx, clusterConfig, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		hub, err := oc.AdminConfigClient().ConfigV1().OperatorHubs().Get(ctx, clusterConfig, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		// Independent cleanup callbacks ensure configuration is restored even if a step fails.
		// DeferCleanup runs LIFO: the first registered callback runs last.
		// Order of execution: restore hub sources → clear condition → restore policy → wait for settle.
		g.DeferCleanup(func(cleanupCtx context.Context) {
			g.By("waiting for NetObserv install to settle after policy restore")
			if network.Spec.NetworkObservability.InstallationPolicy == configv1.NetworkObservabilityInstallAndEnable {
				installed := o.Or(o.Equal("DeploymentComplete"), o.Equal("Installed"))
				o.Eventually(cleanupCtx, func() (string, error) {
					return netobservDeploymentReason(cleanupCtx, oc)
				}, 25*time.Minute, 15*time.Second).Should(installed,
					"NetObserv should finish installing after InstallAndEnable restore")
			} else {
				settled := o.Or(
					o.Equal("DeploymentComplete"),
					o.Equal("Installed"),
					o.Equal("DeploymentTimedOut"),
					o.Equal("OperatorInstallFailed"),
					o.Equal("DeploymentFailed"),
					o.Equal("NoAction"),
					o.Equal("SNO"),
					o.BeEmpty(),
				)
				o.Eventually(cleanupCtx, func() (string, error) {
					return netobservDeploymentReason(cleanupCtx, oc)
				}, 25*time.Minute, 15*time.Second).Should(settled,
					"NetObserv install should settle after policy restore")
			}
		}, g.NodeTimeout(26*time.Minute))
		g.DeferCleanup(func(cleanupCtx context.Context) error {
			return netobservSetPolicy(cleanupCtx, oc, network.Spec.NetworkObservability.InstallationPolicy)
		}, g.NodeTimeout(time.Minute))
		g.DeferCleanup(func(cleanupCtx context.Context) error {
			return netobservUpdateDeploymentCondition(cleanupCtx, oc, nil)
		}, g.NodeTimeout(time.Minute))
		g.DeferCleanup(func(cleanupCtx context.Context) error {
			return netobservSetDefaultSourcesDisabled(cleanupCtx, oc, hub.Spec.DisableAllDefaultSources)
		}, g.NodeTimeout(time.Minute))
	})

	g.It("Network Observability should clean up a timed out OLM installation [Timeout:30m]", func(ctx context.Context) {
		// Detect whether NetObserv is installed by checking for the operator subscription.
		// On connected clusters it is preinstalled and must be removed first.
		// On disconnected clusters the operator is absent, so skip straight to the timeout test.
		// Use --ignore-not-found so absence returns empty output instead of an error.
		subOutput, err := oc.AsAdmin().WithoutNamespace().Run("get").WithContext(ctx).Args(
			"subscription", netobservOperatorNamespace, "-n", netobservOperatorNamespace,
			"--ignore-not-found", "-o=jsonpath={.metadata.name}",
		).Output()
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to query NetObserv subscription")
		netobservPreinstalled := strings.TrimSpace(subOutput) != ""

		if netobservPreinstalled {
			g.By("setting NoAction and uninstalling preinstalled NetObserv")
			o.Expect(netobservSetPolicy(ctx, oc, configv1.NetworkObservabilityNoAction)).To(o.Succeed())

			// Delete FlowCollector first while the operator is still running to clear its finalizer.
			crdOutput, crdErr := oc.AsAdmin().WithoutNamespace().Run("get").WithContext(ctx).Args(
				"crd", "flowcollectors.flows.netobserv.io", "--ignore-not-found", "-o=name",
			).Output()
			o.Expect(crdErr).NotTo(o.HaveOccurred())
			if strings.TrimSpace(crdOutput) != "" {
				err = oc.AsAdmin().WithoutNamespace().Run("delete").WithContext(ctx).Args(
					"flowcollectors.flows.netobserv.io", flowCollectorName, "--ignore-not-found", "--timeout=2m",
				).Execute()
				o.Expect(err).NotTo(o.HaveOccurred())
			}

			for _, args := range [][]string{
				{"subscription", netobservOperatorNamespace, "-n", netobservOperatorNamespace},
				{"csv", "--all", "-n", netobservOperatorNamespace},
				{"operatorgroup", netobservOperatorNamespace, "-n", netobservOperatorNamespace},
				{"installplan", "--all", "-n", netobservOperatorNamespace},
			} {
				err = oc.AsAdmin().WithoutNamespace().Run("delete").WithContext(ctx).Args(append(args, "--timeout=2m")...).Execute()
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to delete %s", args[0])
			}

			if strings.TrimSpace(crdOutput) != "" {
				g.By("deleting the FlowCollector CRD")
				err = oc.AsAdmin().WithoutNamespace().Run("delete").WithContext(ctx).Args(
					"crd", "flowcollectors.flows.netobserv.io", "--timeout=2m",
				).Execute()
				o.Expect(err).NotTo(o.HaveOccurred())
			}
		} else {
			framework.Logf("NetObserv not preinstalled (subscription not found) — proceeding directly to install timeout test")
			o.Expect(netobservSetPolicy(ctx, oc, configv1.NetworkObservabilityNoAction)).To(o.Succeed())

			// Clean up orphaned CSVs if any remain from an interrupted uninstall.
			err = oc.AsAdmin().WithoutNamespace().Run("delete").WithContext(ctx).Args(
				"csv", "--all", "-n", netobservOperatorNamespace, "--ignore-not-found", "--timeout=2m",
			).Execute()
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to delete orphaned CSVs: %v", err)

			// Clean up orphaned FlowCollector CRD if present without a running operator.
			crdOutput, crdErr := oc.AsAdmin().WithoutNamespace().Run("get").WithContext(ctx).Args(
				"crd", "flowcollectors.flows.netobserv.io", "--ignore-not-found", "-o=name",
			).Output()
			o.Expect(crdErr).NotTo(o.HaveOccurred())
			if strings.TrimSpace(crdOutput) != "" {
				// No operator to handle finalizers — check if instance exists, patch out finalizers, then delete.
				fcOutput, fcErr := oc.AsAdmin().WithoutNamespace().Run("get").WithContext(ctx).Args(
					"flowcollectors.flows.netobserv.io", flowCollectorName, "--ignore-not-found", "-o=name",
				).Output()
				o.Expect(fcErr).NotTo(o.HaveOccurred())
				if strings.TrimSpace(fcOutput) != "" {
					err = oc.AsAdmin().WithoutNamespace().Run("patch").WithContext(ctx).Args(
						"flowcollectors.flows.netobserv.io", flowCollectorName,
						"--type=merge", "-p", `{"metadata":{"finalizers":null}}`,
					).Execute()
					o.Expect(err).NotTo(o.HaveOccurred(), "failed to patch FlowCollector finalizers: %v", err)
					err = oc.AsAdmin().WithoutNamespace().Run("delete").WithContext(ctx).Args(
						"flowcollectors.flows.netobserv.io", flowCollectorName, "--ignore-not-found", "--timeout=1m",
					).Execute()
					o.Expect(err).NotTo(o.HaveOccurred(), "failed to delete FlowCollector instance: %v", err)
				}
				err = oc.AsAdmin().WithoutNamespace().Run("delete").WithContext(ctx).Args(
					"crd", "flowcollectors.flows.netobserv.io", "--timeout=2m",
				).Execute()
				o.Expect(err).NotTo(o.HaveOccurred())
			}
		}

		o.Expect(netobservUpdateDeploymentCondition(ctx, oc, nil)).To(o.Succeed())

		g.By("disabling default OperatorHub sources")
		o.Expect(netobservSetDefaultSourcesDisabled(ctx, oc, true)).To(o.Succeed())
		err = oc.AsAdmin().WithoutNamespace().Run("wait").Args(
			"--for=delete", "catalogsource/redhat-operators", "-n", "openshift-marketplace", "--timeout=5m",
		).Execute()
		o.Expect(err).NotTo(o.HaveOccurred())

		// Ignore ResolutionFailed events from earlier attempts.
		eventOptions := metav1.ListOptions{FieldSelector: "reason=ResolutionFailed"}
		previousEvents, err := oc.AdminKubeClient().CoreV1().Events("default").List(ctx, eventOptions)
		o.Expect(err).NotTo(o.HaveOccurred())
		previousCounts := map[string]int32{}
		for _, event := range previousEvents.Items {
			previousCounts[string(event.UID)] = event.Count
		}

		g.By("setting InstallAndEnable and checking installation is in progress without an installed operator")
		o.Expect(netobservSetPolicy(ctx, oc, configv1.NetworkObservabilityInstallAndEnable)).To(o.Succeed())
		installing := o.Or(o.Equal("InstallationInProgress"), o.Equal("InstallingOperator"))
		o.Eventually(ctx, func() (string, error) {
			return netobservDeploymentReason(ctx, oc)
		}, 3*time.Minute, 5*time.Second).Should(installing)
		for _, args := range [][]string{
			{"csv", "-n", netobservOperatorNamespace, "-o=name"},
			{"crd", "flowcollectors.flows.netobserv.io", "--ignore-not-found", "-o=name"},
		} {
			output, _, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(args...).Outputs()
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(strings.TrimSpace(output)).To(o.BeEmpty(), "%s should not exist", args[0])
		}

		g.By("checking ResolutionFailed event counts in the default namespace")
		o.Eventually(ctx, func() (bool, error) {
			events, err := oc.AdminKubeClient().CoreV1().Events("default").List(ctx, eventOptions)
			if err != nil {
				return false, err
			}
			for _, event := range events.Items {
				if event.InvolvedObject.Namespace != netobservOperatorNamespace && event.InvolvedObject.Name != netobservOperatorNamespace && !strings.Contains(event.Message, netobservOperatorNamespace) {
					continue
				}
				if event.Count > previousCounts[string(event.UID)] {
					framework.Logf("ResolutionFailed COUNT=%d FIRST=%s LAST=%s MSG=%s", event.Count, event.FirstTimestamp, event.LastTimestamp, event.Message)
					return true, nil
				}
			}
			return false, nil
		}, 5*time.Minute, 10*time.Second).Should(o.BeTrue())

		g.By("moving the attempt timestamp past 20 minutes and checking deployment timed out")
		expired := time.Now().Add(-21 * time.Minute)
		o.Expect(netobservUpdateDeploymentCondition(ctx, oc, &expired)).To(o.Succeed())
		timedOut := o.Or(o.Equal("DeploymentTimedOut"), o.Equal("OperatorInstallFailed"))
		o.Eventually(ctx, func() (string, error) {
			return netobservDeploymentReason(ctx, oc)
		}, 3*time.Minute, 5*time.Second).Should(timedOut)

		g.By("checking that CNO-created NetObserv resources were deleted")
		err = oc.AsAdmin().WithoutNamespace().Run("wait").Args(
			"--for=delete", "namespace/"+netobservOperatorNamespace, "--timeout=5m",
		).Execute()
		o.Expect(err).NotTo(o.HaveOccurred())
		for _, resource := range []string{"sub", "og", "csv"} {
			output, _, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				resource, "-n", netobservOperatorNamespace, "-o=name",
			).Outputs()
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(strings.TrimSpace(output)).To(o.BeEmpty(), "%s must be absent after install timeout", resource)
		}
		output, _, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
			"project", netobservOperatorNamespace, "--ignore-not-found", "-o=name",
		).Outputs()
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(strings.TrimSpace(output)).To(o.BeEmpty(), "project %s must be absent after install timeout", netobservOperatorNamespace)

		g.By("checking that install timeout reason remains set with no new ResolutionFailed events for two minutes")
		events, err := oc.AdminKubeClient().CoreV1().Events("default").List(ctx, eventOptions)
		o.Expect(err).NotTo(o.HaveOccurred())
		timedOutCounts := map[string]int32{}
		for _, event := range events.Items {
			timedOutCounts[string(event.UID)] = event.Count
		}
		o.Consistently(ctx, func() error {
			reason, err := netobservDeploymentReason(ctx, oc)
			if err != nil {
				return err
			}
			if reason != "DeploymentTimedOut" && reason != "OperatorInstallFailed" {
				return fmt.Errorf("expected install timeout reason, got %q", reason)
			}
			events, err := oc.AdminKubeClient().CoreV1().Events("default").List(ctx, eventOptions)
			if err != nil {
				return err
			}
			for _, event := range events.Items {
				if event.InvolvedObject.Namespace != netobservOperatorNamespace && event.InvolvedObject.Name != netobservOperatorNamespace && !strings.Contains(event.Message, netobservOperatorNamespace) {
					continue
				}
				count, existed := timedOutCounts[string(event.UID)]
				if !existed || event.Count > count {
					return fmt.Errorf("new ResolutionFailed event after timeout: count=%d, previous=%d, message=%s", event.Count, count, event.Message)
				}
			}
			return nil
		}, 2*time.Minute, 5*time.Second).Should(o.Succeed())

		g.By("re-enabling default OperatorHub sources and clearing netobserv deployment condition")
		o.Expect(netobservSetDefaultSourcesDisabled(ctx, oc, false)).To(o.Succeed())
		o.Expect(netobservUpdateDeploymentCondition(ctx, oc, nil)).To(o.Succeed())
	}, g.SpecTimeout(30*time.Minute))
})

// A nil timestamp clears the terminal state; a timestamp ages an actual failed attempt.
func netobservUpdateDeploymentCondition(ctx context.Context, oc *exutil.CLI, expired *time.Time) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		client := oc.AdminOperatorClient().OperatorV1().Networks()
		network, err := client.Get(ctx, clusterConfig, metav1.GetOptions{})
		if err != nil {
			return err
		}
		found := false
		conditions := make([]operatorv1.OperatorCondition, 0, len(network.Status.Conditions))
		isNetobservCondition := func(t string) bool {
			for _, ct := range netobservConditionTypes {
				if t == ct {
					return true
				}
			}
			return false
		}
		for _, condition := range network.Status.Conditions {
			if isNetobservCondition(condition.Type) {
				found = true
				if expired == nil {
					continue
				}
				if condition.Status != operatorv1.ConditionFalse ||
					(condition.Reason != "InstallationInProgress" && condition.Reason != "InstallingOperator") {
					return fmt.Errorf("expected a blocked installation, got %+v", condition)
				}
				condition.LastTransitionTime = metav1.NewTime(*expired)
			}
			conditions = append(conditions, condition)
		}
		if expired != nil && !found {
			return fmt.Errorf("missing netobserv deployment condition (checked %v)", netobservConditionTypes)
		}
		network.Status.Conditions = conditions
		_, err = client.UpdateStatus(ctx, network, metav1.UpdateOptions{})
		return err
	})
}

func netobservSetPolicy(ctx context.Context, oc *exutil.CLI, policy configv1.NetworkObservabilityInstallationPolicy) error {
	patch := fmt.Sprintf(`{"spec":{"networkObservability":{"installationPolicy":%q}}}`, policy)
	if policy == "" {
		patch = `{"spec":{"networkObservability":null}}`
	}
	_, err := oc.AdminConfigClient().ConfigV1().Networks().Patch(ctx, clusterConfig, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	return err
}

func netobservSetDefaultSourcesDisabled(ctx context.Context, oc *exutil.CLI, disabled bool) error {
	patch := fmt.Appendf(nil, `{"spec":{"disableAllDefaultSources":%t}}`, disabled)
	_, err := oc.AdminConfigClient().ConfigV1().OperatorHubs().Patch(ctx, clusterConfig, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

func netobservDeploymentReason(ctx context.Context, oc *exutil.CLI) (string, error) {
	network, err := oc.AdminOperatorClient().OperatorV1().Networks().Get(ctx, clusterConfig, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	for _, condition := range network.Status.Conditions {
		for _, ct := range netobservConditionTypes {
			if condition.Type == ct {
				return condition.Reason, nil
			}
		}
	}
	return "", nil
}
