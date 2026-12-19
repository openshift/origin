package topology_transitions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	etcdhelpers "github.com/openshift/origin/test/extended/etcd/helpers"
	exutil "github.com/openshift/origin/test/extended/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"
)

const (
	recoverySuite            = "openshift/topology-transitions/recovery"
	workersReady             = "WorkerCapableNodesReady"
	recoveryCordonAnnotation = "e2e.openshift.io/topology-recovery-cordon"
)

func supportsRecoveryTarget(target transitionTarget) bool {
	for _, definition := range transitionDefinitions {
		if definition.Target == target.Topology && definition.TargetNodes == target.nodeCounts && definition.isStandaloneInfrastructureTransition() {
			return true
		}
	}
	return false
}

func registerRecoveryTest(target transitionTarget) {
	g.Describe(suiteTags+"[Suite:"+recoverySuite+"][Disruptive] Infrastructure topology recovery", func() {
		oc := exutil.NewCLIWithoutNamespace("topology-transitions-recovery").AsAdmin()

		g.It("checks that the controller resumes the same infrastructure transition after restoring worker schedulability (direct API request) [Timeout:60m][apigroup:config.openshift.io][apigroup:operator.openshift.io]", func(ctx context.Context) {
			definition, source := selectTransitionForCluster(ctx, oc, target)
			o.Expect(definition.isStandaloneInfrastructureTransition()).To(o.BeTrue(), "recovery requires the standalone infrastructure fixture")
			o.Expect(checkNodeCounts(ctx, oc, definition.SourceNodes)).To(o.Succeed(), "recovery fixture has unexpected source node counts")
			waitForEvaluation(ctx, oc, definition, expectAllChecksToPass)

			factory := etcdhelpers.NewEtcdClientFactory(oc.AdminKubeClient())
			before := captureControlPlane(ctx, oc, factory, definition.SourceNodes.ControlPlaneNodes)
			nodes := oc.AdminKubeClient().CoreV1().Nodes()
			worker := selectRecoveryWorker(ctx, nodes)
			cordonOwner := string(uuid.NewUUID())

			// The update may take effect even if the API response is lost.
			restored := false
			g.DeferCleanup(func(ctx g.SpecContext) {
				if !restored {
					o.Expect(restoreRecoveryWorker(ctx, nodes, worker, cordonOwner)).To(o.Succeed(), "failed to restore the worker's schedulability")
				}
			}, g.NodeTimeout(time.Minute))

			g.By("cordoning one dedicated worker without evicting workloads")
			o.Expect(cordonRecoveryWorker(ctx, nodes, worker, cordonOwner)).To(o.Succeed(), "failed to cordon the selected worker")

			blocked := *definition
			blocked.ExpectedPreflightChecks = maps.Clone(definition.ExpectedPreflightChecks)
			blocked.ExpectedPreflightChecks[workersReady] = false
			waitForEvaluation(ctx, oc, &blocked, expectConfiguredPreflightResults)

			g.By("recording one infrastructure request while the worker prerequisite is blocked")
			// The CLI refuses blocked preflight. Exercise controller recovery through the API.
			_, intent := definition.topologyRequest(source.Spec)
			var requested *configv1.Infrastructure
			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current, err := getInfrastructure(ctx, oc)
				if err != nil {
					return err
				}
				requireIdleSource(current, definition)
				if current.UID != source.UID || current.Generation != source.Generation {
					return fmt.Errorf("Infrastructure identity or generation changed before submitting the recovery request")
				}
				if err := checkTransitionEvaluation(current, &blocked, expectConfiguredPreflightResults); err != nil {
					return err
				}
				patch, err := json.Marshal(map[string]map[string]string{
					"metadata": {"resourceVersion": current.ResourceVersion},
					"spec":     {"infrastructureTopology": string(intent.InfrastructureTopology)},
				})
				if err != nil {
					return err
				}
				requested, err = oc.AdminConfigClient().ConfigV1().Infrastructures().Patch(ctx, infraName, types.MergePatchType, patch, metav1.PatchOptions{})
				return err
			})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to submit the blocked infrastructure request")
			o.Expect(requested.UID).To(o.Equal(source.UID), "the request must keep the source Infrastructure identity")
			o.Expect(requested.Generation).To(o.BeNumerically(">", source.Generation), "the request must advance Infrastructure generation")
			o.Expect(topologyIntent(requested.Spec)).To(o.Equal(intent), "the request must change only infrastructure topology")

			g.By("verifying the controller blocks this request before changing topology")
			o.Eventually(func() error {
				infra, err := getInfrastructure(ctx, oc)
				if err != nil {
					return err
				}
				if infra.UID != requested.UID || infra.Generation != requested.Generation || topologyIntent(infra.Spec) != intent {
					return o.StopTrying("the pending request was replaced")
				}
				if !definition.matchesSource(infra) {
					return o.StopTrying("observed topology changed while the worker was cordoned")
				}
				if err := checkTransitionEvaluation(infra, &blocked, expectConfiguredPreflightResults); err != nil {
					return err
				}
				cco, err := oc.AdminOperatorClient().OperatorV1().Configs().Get(ctx, "cluster", metav1.GetOptions{})
				if err != nil {
					return err
				}
				upgradeable := v1helpers.FindOperatorCondition(cco.Status.Conditions, "TopologyTransitionControllerUpgradeable")
				if upgradeable == nil || upgradeable.Status != operatorv1.ConditionFalse || upgradeable.Reason != "PreflightCheckFailed" {
					return fmt.Errorf("waiting for the topology controller to report the preflight block")
				}
				return nil
			}).WithContext(ctx).WithTimeout(10*time.Minute).WithPolling(5*time.Second).Should(o.Succeed(), "the controller must keep the original request blocked while the worker is cordoned")

			g.By("restoring worker schedulability and waiting for the same request to complete")
			o.Expect(restoreRecoveryWorker(ctx, nodes, worker, cordonOwner)).To(o.Succeed(), "failed to restore the selected worker before waiting for recovery")
			restored = true
			o.Eventually(func() error {
				infra, err := getInfrastructure(ctx, oc)
				if err != nil {
					return err
				}
				err = checkTransitionCompleted(infra, requested.UID, requested.Generation, intent, definition)
				if errors.Is(err, errTransitionRequestChanged) || errors.Is(err, errControlPlaneTopologyChanged) {
					return o.StopTrying(err.Error())
				}
				return err
			}).WithContext(ctx).WithTimeout(20*time.Minute).WithPolling(10*time.Second).Should(o.Succeed(), "the original infrastructure request did not complete after worker recovery")
			o.Eventually(func() error {
				return checkOperatorsSettled(ctx, oc.AdminConfigClient().ConfigV1())
			}).WithContext(ctx).WithTimeout(5*time.Minute).WithPolling(10*time.Second).Should(o.Succeed(), "cluster operators did not settle after recovery")
			after := captureControlPlane(ctx, oc, factory, definition.TargetNodes.ControlPlaneNodes)
			o.Expect(after.checkUnchanged(before)).To(o.Succeed(), "the recovery transition must preserve control-plane node and voting etcd member identities")
		})
	})
}

func selectRecoveryWorker(ctx context.Context, nodes coreclient.NodeInterface) *corev1.Node {
	list, err := nodes.List(ctx, metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/worker"})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to list worker nodes for recovery")
	var workers []*corev1.Node
	for i := range list.Items {
		node := &list.Items[i]
		if recoveryWorkerEligible(node) {
			workers = append(workers, node)
		}
	}
	o.Expect(workers).To(o.HaveLen(2), "recovery requires two Ready, schedulable, dedicated workers without a recovery cordon marker")
	return workers[0]
}

func recoveryWorkerEligible(node *corev1.Node) bool {
	_, worker := node.Labels["node-role.kubernetes.io/worker"]
	_, arbiter := node.Labels["node-role.kubernetes.io/arbiter"]
	_, hasCordonOwner := node.Annotations[recoveryCordonAnnotation]
	return worker && !arbiter && !hasCordonOwner && !isControlPlaneNode(node.Labels) && !node.Spec.Unschedulable && nodeIsReady(*node)
}

func cordonRecoveryWorker(ctx context.Context, nodes coreclient.NodeInterface, original *corev1.Node, cordonOwner string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := nodes.Get(ctx, original.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current.UID != original.UID || !recoveryWorkerEligible(current) {
			return fmt.Errorf("worker %s changed or is no longer eligible for recovery cordon", original.Name)
		}
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		// Record ownership and cordon in the same resource-versioned update.
		current.Annotations[recoveryCordonAnnotation] = cordonOwner
		current.Spec.Unschedulable = true
		_, err = nodes.Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
}

func restoreRecoveryWorker(ctx context.Context, nodes coreclient.NodeInterface, original *corev1.Node, cordonOwner string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := nodes.Get(ctx, original.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current.UID != original.UID {
			return fmt.Errorf("worker %s was replaced; refusing to modify its replacement", original.Name)
		}
		if owner, ok := current.Annotations[recoveryCordonAnnotation]; !ok || owner != cordonOwner {
			return nil
		}
		delete(current.Annotations, recoveryCordonAnnotation)
		current.Spec.Unschedulable = false
		_, err = nodes.Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
}
