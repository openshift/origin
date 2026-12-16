package topology_transitions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	etcdhelpers "github.com/openshift/origin/test/extended/etcd/helpers"
	exutil "github.com/openshift/origin/test/extended/util"
	"github.com/openshift/origin/test/extended/util/image"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	preconditionWaitTimeout = 20 * time.Minute
	baselineWorkloadName    = "topology-transitions-baseline"
	nodeWorkloadName        = "topology-transitions-nodes"
	suiteTags               = "[sig-etcd][sig-node][OCPFeatureGate:MutableTopology][Serial]"
)

func init() {
	target, err := transitionTargetFromEnvironment(os.Getenv)
	if err == nil && !supportsTarget(target) {
		err = fmt.Errorf("no supported target matches control-plane=%s infrastructure=%s node counts=%+v", target.Topology.ControlPlaneTopology, target.Topology.InfrastructureTopology, target.nodeCounts)
	}
	if err != nil {
		registerTargetError("openshift/topology-transitions/preflight", "45m", "", err)
		registerTargetError("openshift/topology-transitions", "195m", "[Disruptive]", err)
		registerTargetError(recoverySuite, "60m", "[Disruptive]", err)
		return
	}

	if supportsRecoveryTarget(target) {
		registerRecoveryTest(target)
	}
	registerPreflightTest(target)
	registerTransitionTest(target)
}

func registerTargetError(suite, timeout, extraTags string, err error) {
	g.Describe(suiteTags+"[Suite:"+suite+"]"+extraTags+" transition target configuration", func() {
		g.It("requires valid configuration [Timeout:"+timeout+"]", func() {
			o.Expect(err).NotTo(o.HaveOccurred(), "transition target configuration is invalid: %v", err)
		})
	})
}

func selectTransitionForCluster(ctx context.Context, oc *exutil.CLI, target transitionTarget) (*transitionDefinition, *configv1.Infrastructure) {
	gateEnabled, err := exutil.IsFeatureGateEnabled(ctx, oc.AdminConfigClient(), "MutableTopology")
	o.Expect(err == nil).To(o.BeTrue(), "failed to read the effective MutableTopology feature gate")
	o.Expect(gateEnabled).To(o.BeTrue(), "the fixture must have MutableTopology enabled")

	infra, err := getInfrastructure(ctx, oc)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to get cluster Infrastructure")

	definition, err := selectTransitionDefinition(infra, target)
	o.Expect(err).NotTo(o.HaveOccurred(), "source and target must match one supported transition definition")

	requireIdleSource(infra, definition)

	return definition, infra
}

func requireIdleSource(infra *configv1.Infrastructure, definition *transitionDefinition) {
	o.Expect(definition.matchesSource(infra)).To(o.BeTrue(), "cluster must match the source for %s", definition.Name)

	// Do not run against a pending request: preflight must not admit a transition.
	o.Expect(infra.Spec.ControlPlaneTopology == "" || infra.Spec.ControlPlaneTopology == definition.Source.ControlPlaneTopology).To(o.BeTrue(), "a topology transition request is already pending")
	o.Expect(infra.Spec.InfrastructureTopology == "" || infra.Spec.InfrastructureTopology == definition.Source.InfrastructureTopology).To(o.BeTrue(), "a topology transition request is already pending")
}

func waitForEvaluation(ctx context.Context, oc *exutil.CLI, definition *transitionDefinition, expectation evaluationExpectation) {
	o.Eventually(func() error {
		infra, err := getInfrastructure(ctx, oc)
		if err != nil {
			return err
		}

		return checkTransitionEvaluation(infra, definition, expectation)
	}).WithContext(ctx).WithTimeout(preconditionWaitTimeout).WithPolling(15*time.Second).Should(o.Succeed(), "transition evaluation did not reach the expected current results")
}

func registerPreflightTest(target transitionTarget) {
	g.Describe(suiteTags+"[Suite:openshift/topology-transitions/preflight] Topology transition preflight", func() {
		oc := exutil.NewCLIWithoutNamespace("topology-transitions-preflight").AsAdmin()

		g.It("reports the expected preflight checks [Timeout:45m][apigroup:config.openshift.io][apigroup:operator.openshift.io]", func(ctx context.Context) {
			definition, before := selectTransitionForCluster(ctx, oc, target)

			g.By("checking the source node counts for " + definition.Name)
			o.Expect(checkNodeCounts(ctx, oc, definition.SourceNodes)).To(o.Succeed(), "source node counts do not match the transition definition")
			factory := etcdhelpers.NewEtcdClientFactory(oc.AdminKubeClient())
			o.Expect(etcdhelpers.EnsureVotingMembersCount(ctx, g.GinkgoT(), factory, oc.AdminKubeClient(), definition.SourceNodes.ControlPlaneNodes+definition.SourceNodes.ArbiterNodes)).To(o.Succeed(), "source etcd voting member count does not match the transition definition")

			g.By("waiting for the expected preflight results for " + definition.Name)
			waitForEvaluation(ctx, oc, definition, expectConfiguredPreflightResults)

			after, err := getInfrastructure(ctx, oc)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get cluster Infrastructure")
			requireIdleSource(after, definition)
			o.Expect(after.UID).To(o.Equal(before.UID), "the Infrastructure resource changed identity during preflight")
			o.Expect(after.Generation).To(o.Equal(before.Generation), "preflight must leave the Infrastructure generation unchanged")
			o.Expect(equality.Semantic.DeepEqual(after.Spec, before.Spec)).To(o.BeTrue(), "preflight must leave the topology request unchanged")
		})
	})
}

func registerTransitionTest(target transitionTarget) {
	g.Describe(suiteTags+"[Suite:openshift/topology-transitions][Disruptive] Topology transition", func() {
		oc := exutil.NewCLI("topology-transitions").AsAdmin()

		g.It("completes the configured topology transition [Timeout:195m][apigroup:config.openshift.io][apigroup:operator.openshift.io]", func(ctx context.Context) {
			definition, source := selectTransitionForCluster(ctx, oc, target)

			g.By("checking the exact target node counts before the transition")
			o.Expect(checkNodeCounts(ctx, oc, target.nodeCounts)).To(o.Succeed(), "target node counts do not match before the transition")

			g.By("waiting for all transition preflight checks to pass for " + definition.Name)
			waitForEvaluation(ctx, oc, definition, expectAllChecksToPass)

			standalone := definition.isStandaloneInfrastructureTransition()
			if standalone {
				g.By("checking Ingress, Monitoring, and Console replica readiness on the source")
				o.Eventually(func() error {
					return checkStandaloneInfrastructureReplicas(ctx, oc.AdminKubeClient().AppsV1(), 1)
				}).WithContext(ctx).WithTimeout(5*time.Minute).WithPolling(10*time.Second).Should(o.Succeed(), "infrastructure workloads did not reach their expected readiness before the transition")
			}

			g.By("creating and checking the baseline workload")
			o.Expect(createBaselineWorkload(ctx, oc)).To(o.Succeed(), "failed to create the baseline workload")
			o.Eventually(func() error {
				return checkBaselineWorkloadReady(ctx, oc.AdminKubeClient().AppsV1().Deployments(oc.Namespace()))
			}).WithContext(ctx).WithTimeout(5*time.Minute).WithPolling(2*time.Second).Should(o.Succeed(), "baseline deployment did not become ready before the transition")

			factory := etcdhelpers.NewEtcdClientFactory(oc.AdminKubeClient())
			var beforeControlPlane controlPlaneSnapshot
			preserveControlPlane := definition.Source.ControlPlaneTopology == definition.Target.ControlPlaneTopology
			if preserveControlPlane {
				g.By("recording control-plane node identities and voting etcd members")
				beforeControlPlane = captureControlPlane(ctx, oc, factory, definition.SourceNodes.ControlPlaneNodes)
			}

			// Refresh the generation and recheck the source and absence of a pending
			// request after the waits, just before submitting our own request.
			before, err := getInfrastructure(ctx, oc)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get cluster Infrastructure")
			requireIdleSource(before, definition)
			o.Expect(before.UID).To(o.Equal(source.UID), "the Infrastructure resource changed identity before the request")
			o.Expect(checkTransitionEvaluation(before, definition, expectAllChecksToPass)).To(o.Succeed(), "preflight must still pass for the current generation before submitting the request")
			args, expectedIntent := definition.topologyRequest(before.Spec)

			g.By("requesting the topology transition through oc adm")
			// Output logs raw stdout and stderr on failure; keep them out of suite logs.
			commandCtx, cancelCommand := context.WithTimeout(ctx, 5*time.Minute)
			defer cancelCommand()

			command, _, _, err := oc.Run("adm", "transition", "topology").Args(args...).EnvVar("OC_ENABLE_CMD_TRANSITION_TOPOLOGY", "true").Background()
			o.Expect(err == nil).To(o.BeTrue(), "could not start oc adm transition topology; check that oc is installed and executable")

			stop := context.AfterFunc(commandCtx, func() {
				_ = command.Process.Kill()
			})

			err = command.Wait()
			stop()
			if err != nil {
				if commandCtx.Err() != nil {
					g.Fail("oc adm transition topology timed out or was cancelled")
				}
				if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
					g.Fail(fmt.Sprintf("oc adm transition topology failed with exit code %d", exitErr.ExitCode()))
				}

				g.Fail("failed to wait for oc adm transition topology")
			}
			cancelCommand()

			requested, err := getInfrastructure(ctx, oc)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get cluster Infrastructure")
			o.Expect(requested.UID).To(o.Equal(before.UID), "the Infrastructure resource changed identity after submitting the request")
			o.Expect(topologyIntent(requested.Spec)).To(o.Equal(expectedIntent), "the CLI did not record the expected topology request")
			o.Expect(requested.Generation).To(o.BeNumerically(">", before.Generation), "the CLI must submit a new request")
			requestGeneration := requested.Generation

			g.By("waiting for this request to complete and reach both target topologies")
			o.Eventually(func() error {
				infra, err := getInfrastructure(ctx, oc)
				if err != nil {
					return err
				}
				err = checkTransitionCompleted(infra, requested.UID, requestGeneration, expectedIntent, definition)
				if errors.Is(err, errTransitionRequestChanged) || errors.Is(err, errControlPlaneTopologyChanged) {
					return o.StopTrying(err.Error())
				}
				return err
			}).WithContext(ctx).WithTimeout(90*time.Minute).WithPolling(15*time.Second).Should(o.Succeed(), "topology transition did not complete with both target topologies for the current request")

			g.By("waiting for operators and exact node counts to settle")
			o.Eventually(func() error {
				return checkOperatorsSettled(ctx, oc.AdminConfigClient().ConfigV1())
			}).WithContext(ctx).WithTimeout(20*time.Minute).WithPolling(10*time.Second).Should(o.Succeed(), "operators did not settle after the transition")
			o.Eventually(func() error {
				return checkNodeCounts(ctx, oc, target.nodeCounts)
			}).WithContext(ctx).WithTimeout(10*time.Minute).WithPolling(15*time.Second).Should(o.Succeed(), "target node counts did not settle after the transition")

			if standalone {
				g.By("checking Ingress, Monitoring, and Console replica readiness on the target")
				o.Eventually(func() error {
					return checkStandaloneInfrastructureReplicas(ctx, oc.AdminKubeClient().AppsV1(), 2)
				}).WithContext(ctx).WithTimeout(5*time.Minute).WithPolling(10*time.Second).Should(o.Succeed(), "infrastructure workloads did not reach their expected readiness after the transition")
			}

			g.By("checking etcd voting members and health")
			o.Expect(etcdhelpers.EnsureVotingMembersCount(ctx, g.GinkgoT(), factory, oc.AdminKubeClient(), target.ControlPlaneNodes+target.ArbiterNodes)).To(o.Succeed(), "etcd voting member count did not reach the target after the transition")
			o.Eventually(func() error {
				return checkEtcdHealthy(ctx, oc)
			}).WithContext(ctx).WithTimeout(10*time.Minute).WithPolling(15*time.Second).Should(o.Succeed(), "etcd did not become healthy after the transition")

			if preserveControlPlane {
				g.By("verifying the same control-plane nodes and voting etcd members remain")
				afterControlPlane := captureControlPlane(ctx, oc, factory, definition.TargetNodes.ControlPlaneNodes)
				o.Expect(afterControlPlane.checkUnchanged(beforeControlPlane)).To(o.Succeed(), "the infrastructure-only transition must preserve control-plane node and voting etcd member identities")
			}

			g.By("checking the baseline workload after the transition")
			o.Eventually(func() error {
				return checkBaselineWorkloadReady(ctx, oc.AdminKubeClient().AppsV1().Deployments(oc.Namespace()))
			}).WithContext(ctx).WithTimeout(2*time.Minute).WithPolling(2*time.Second).Should(o.Succeed(), "baseline deployment did not become ready after the transition")

			g.By("checking that a new workload runs on every target node")
			o.Expect(createNodeWorkload(ctx, oc)).To(o.Succeed(), "failed to create the node workload")
			expectedNodes := target.ControlPlaneNodes + target.ComputeNodes + target.ArbiterNodes
			o.Eventually(func() error {
				return checkNodeWorkloadReady(ctx, oc.AdminKubeClient().AppsV1().DaemonSets(oc.Namespace()), expectedNodes)
			}).WithContext(ctx).WithTimeout(5*time.Minute).WithPolling(2*time.Second).Should(o.Succeed(), "node workload did not become ready on every target node after the transition")

			final, err := getInfrastructure(ctx, oc)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to get final cluster Infrastructure")
			o.Expect(checkTransitionCompleted(final, requested.UID, requestGeneration, expectedIntent, definition)).To(o.Succeed(), "this request must still be complete at the end of the test")
		})
	})
}

func createNodeWorkload(ctx context.Context, oc *exutil.CLI) error {
	daemonSet := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nodeWorkloadName,
			Namespace: oc.Namespace(),
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": nodeWorkloadName},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": nodeWorkloadName},
				},
				Spec: corev1.PodSpec{
					// Include nodes reserved for control-plane or arbiter workloads.
					Tolerations: []corev1.Toleration{{
						Operator: corev1.TolerationOpExists,
						Effect:   corev1.TaintEffectNoSchedule,
					}},
					Containers: []corev1.Container{{
						Name:    "workload",
						Image:   image.ShellImage(),
						Command: []string{"sleep", "infinity"},
					}},
				},
			},
		},
	}
	_, err := oc.KubeClient().AppsV1().DaemonSets(oc.Namespace()).Create(ctx, daemonSet, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create node workload")
	}

	return nil
}

// The baseline workload checks availability before and after the transition.
func createBaselineWorkload(ctx context.Context, oc *exutil.CLI) error {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      baselineWorkloadName,
			Namespace: oc.Namespace(),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(2)),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": baselineWorkloadName},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": baselineWorkloadName},
				},
				Spec: corev1.PodSpec{
					// Allow scheduling when the source has only one eligible node.
					// This constraint encourages spread when pods are placed;
					// it does not move pods that are already running.
					TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
						MaxSkew:           1,
						TopologyKey:       "kubernetes.io/hostname",
						WhenUnsatisfiable: corev1.ScheduleAnyway,
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"app": baselineWorkloadName},
						},
					}},
					Containers: []corev1.Container{{
						Name:    "workload",
						Image:   image.ShellImage(),
						Command: []string{"sleep", "infinity"},
					}},
				},
			},
		},
	}
	_, err := oc.KubeClient().AppsV1().Deployments(oc.Namespace()).Create(ctx, deployment, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create baseline workload")
	}

	return nil
}
