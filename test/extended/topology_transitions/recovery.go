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

		g.It("checks that the controller resumes the same infrastructure transition after restoring worker schedulability [Timeout:60m][apigroup:config.openshift.io][apigroup:operator.openshift.io]", func(ctx context.Context) {
			definition, source := selectTransitionForCluster(ctx, oc, target)
			o.Expect(definition.isStandaloneInfrastructureTransition()).To(o.BeTrue(), "recovery requires the standalone infrastructure fixture")
			o.Expect(checkNodeCounts(ctx, oc, definition.SourceNodes)).To(o.Succeed())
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
			// Record ownership and cordon the node in the same resource-versioned update.
			if worker.Annotations == nil {
				worker.Annotations = map[string]string{}
			}
			worker.Annotations[recoveryCordonAnnotation] = cordonOwner
			worker.Spec.Unschedulable = true
			_, err := nodes.Update(ctx, worker, metav1.UpdateOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to cordon the selected worker")

			blocked := *definition
			blocked.ExpectedPreflightChecks = maps.Clone(definition.ExpectedPreflightChecks)
			blocked.ExpectedPreflightChecks[workersReady] = false
			waitForEvaluation(ctx, oc, &blocked, expectConfiguredPreflightResults)

			g.By("recording one infrastructure request while the worker prerequisite is blocked")
			current, err := getInfrastructure(ctx, oc)
			o.Expect(err).NotTo(o.HaveOccurred())
			requireIdleSource(current, definition)
			o.Expect(current.UID).To(o.Equal(source.UID))
			o.Expect(current.Generation).To(o.Equal(source.Generation))
			o.Expect(checkTransitionEvaluation(current, &blocked, expectConfiguredPreflightResults)).To(o.Succeed())
			// The CLI refuses requests while preflight is blocked. Submit the spec once,
			// with the observed resource version, to test controller recovery.
			_, intent := definition.topologyRequest(current.Spec)
			patch, err := json.Marshal(map[string]map[string]string{
				"metadata": {"resourceVersion": current.ResourceVersion},
				"spec":     {"infrastructureTopology": string(intent.InfrastructureTopology)},
			})
			o.Expect(err).NotTo(o.HaveOccurred())
			requested, err := oc.AdminConfigClient().ConfigV1().Infrastructures().Patch(ctx, infraName, types.MergePatchType, patch, metav1.PatchOptions{})
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(requested.UID).To(o.Equal(source.UID))
			o.Expect(requested.Generation).To(o.BeNumerically(">", source.Generation))
			o.Expect(topologyIntent(requested.Spec)).To(o.Equal(intent))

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
			}).WithContext(ctx).WithTimeout(10 * time.Minute).WithPolling(5 * time.Second).Should(o.Succeed())

			g.By("restoring worker schedulability and waiting for the same request to complete")
			o.Expect(restoreRecoveryWorker(ctx, nodes, worker, cordonOwner)).To(o.Succeed())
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
			}).WithContext(ctx).WithTimeout(20 * time.Minute).WithPolling(10 * time.Second).Should(o.Succeed())
			o.Eventually(func() error {
				return checkOperatorsSettled(ctx, oc.AdminConfigClient().ConfigV1())
			}).WithContext(ctx).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(o.Succeed())
			after := captureControlPlane(ctx, oc, factory, definition.TargetNodes.ControlPlaneNodes)
			o.Expect(after.checkUnchanged(before)).To(o.Succeed(), "the recovery transition must preserve control-plane node and voting etcd member identities")
		})
	})
}

func selectRecoveryWorker(ctx context.Context, nodes coreclient.NodeInterface) *corev1.Node {
	list, err := nodes.List(ctx, metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/worker"})
	o.Expect(err).NotTo(o.HaveOccurred())
	var workers []*corev1.Node
	for i := range list.Items {
		node := &list.Items[i]
		_, arbiter := node.Labels["node-role.kubernetes.io/arbiter"]
		_, hasCordonOwner := node.Annotations[recoveryCordonAnnotation]
		if !arbiter && !hasCordonOwner && !isControlPlaneNode(node.Labels) && !node.Spec.Unschedulable && nodeIsReady(*node) {
			workers = append(workers, node)
		}
	}
	o.Expect(workers).To(o.HaveLen(2), "recovery requires two Ready, schedulable, dedicated workers without a recovery cordon marker")
	return workers[0]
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
