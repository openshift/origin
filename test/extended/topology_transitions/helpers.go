package topology_transitions

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	configclient "github.com/openshift/client-go/config/clientset/versioned/typed/config/v1"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	etcdhelpers "github.com/openshift/origin/test/extended/etcd/helpers"
	exutil "github.com/openshift/origin/test/extended/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	appsclient "k8s.io/client-go/kubernetes/typed/apps/v1"
)

const (
	infraName                       = "cluster"
	etcdName                        = "cluster"
	etcdMembersAvailableCondition   = "EtcdMembersAvailable"
	etcdMembersProgressingCondition = "EtcdMembersProgressing"
)

type evaluationExpectation int

const (
	expectAllChecksToPass evaluationExpectation = iota
	expectConfiguredPreflightResults
)

func getInfrastructure(ctx context.Context, oc *exutil.CLI) (*configv1.Infrastructure, error) {
	infra, err := oc.AdminConfigClient().ConfigV1().Infrastructures().Get(ctx, infraName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster Infrastructure")
	}

	return infra, nil
}

// Check the report and every check against the current Infrastructure generation.
// ExpectedPreflightChecks values apply only during preflight; transition runs
// require every check to be True.
func checkTransitionEvaluation(infra *configv1.Infrastructure, definition *transitionDefinition, expectation evaluationExpectation) error {
	evaluated := meta.FindStatusCondition(infra.Status.TopologyTransitionStatus.Conditions, configv1.TopologyTransitionsEvaluatedConditionType)
	if evaluated == nil || evaluated.Status != metav1.ConditionTrue || evaluated.ObservedGeneration != infra.Generation {
		return fmt.Errorf("waiting for a current TopologyTransitionsEvaluated=True result")
	}

	var matching *configv1.TopologyTransition
	for i := range infra.Status.TopologyTransitionStatus.Transitions {
		transition := &infra.Status.TopologyTransitionStatus.Transitions[i]
		if transition.Source == definition.Source && transition.Target == definition.Target {
			if matching != nil {
				return o.StopTrying("multiple entries match the source and target topologies")
			}
			matching = transition
		}
	}
	if matching == nil {
		return o.StopTrying("no transition entry matches the source and target topologies")
	}

	available := meta.FindStatusCondition(matching.Evaluations, configv1.TopologyTransitionAvailableConditionType)
	wantAvailable := metav1.ConditionTrue
	if expectation == expectConfiguredPreflightResults {
		for _, expectedToPass := range definition.ExpectedPreflightChecks {
			if !expectedToPass {
				wantAvailable = metav1.ConditionFalse
				break
			}
		}
	}
	if available == nil || available.ObservedGeneration != infra.Generation || available.Status != wantAvailable {
		return fmt.Errorf("waiting for current TopologyTransitionAvailable=%s", wantAvailable)
	}
	if wantAvailable == metav1.ConditionFalse && available.Reason != "PreflightCheckFailed" {
		return fmt.Errorf("expected availability reason PreflightCheckFailed")
	}

	for name, expectedToPass := range definition.ExpectedPreflightChecks {
		condition := meta.FindStatusCondition(matching.Evaluations, name)
		want := metav1.ConditionTrue
		if expectation == expectConfiguredPreflightResults && !expectedToPass {
			want = metav1.ConditionFalse
		}
		if condition == nil || condition.ObservedGeneration != infra.Generation || condition.Status != want {
			return fmt.Errorf("waiting for current %s=%s", name, want)
		}
		if want == metav1.ConditionFalse && condition.Reason != "PreflightCheckFailed" {
			return fmt.Errorf("expected %s reason PreflightCheckFailed", name)
		}
	}
	for _, condition := range matching.Evaluations {
		if condition.Type == configv1.TopologyTransitionAvailableConditionType {
			continue
		}
		if _, known := definition.ExpectedPreflightChecks[condition.Type]; !known &&
			(condition.Status != metav1.ConditionTrue || condition.ObservedGeneration != infra.Generation) {
			return fmt.Errorf("remaining check %s must be current and True", condition.Type)
		}
	}

	return nil
}

var (
	errTransitionRequestChanged    = errors.New("the topology request changed during the transition")
	errControlPlaneTopologyChanged = errors.New("the observed control-plane topology changed during an infrastructure-only transition")
)

func checkTransitionCompleted(infra *configv1.Infrastructure, uid types.UID, generation int64, intent configv1.TopologyState, definition *transitionDefinition) error {
	if infra.UID != uid || infra.Generation != generation || topologyIntent(infra.Spec) != intent {
		return errTransitionRequestChanged
	}
	if definition.Source.ControlPlaneTopology == definition.Target.ControlPlaneTopology &&
		infra.Status.ControlPlaneTopology != definition.Target.ControlPlaneTopology {
		return errControlPlaneTopologyChanged
	}
	completed := meta.FindStatusCondition(infra.Status.TopologyTransitionStatus.Conditions, configv1.TopologyTransitionCompletedConditionType)
	if completed == nil || completed.ObservedGeneration != generation || completed.Status != metav1.ConditionTrue {
		return fmt.Errorf("waiting for TopologyTransitionCompleted=True for generation %d", generation)
	}
	if infra.Status.ControlPlaneTopology != definition.Target.ControlPlaneTopology ||
		infra.Status.InfrastructureTopology != definition.Target.InfrastructureTopology {
		return fmt.Errorf("topology status has not reached both targets")
	}
	return nil
}

// Compare identities as well as counts so a same-sized replacement cannot pass.
type controlPlaneSnapshot struct {
	nodes        map[string]types.UID
	votingMember map[uint64]string
}

func (after controlPlaneSnapshot) checkUnchanged(before controlPlaneSnapshot) error {
	if !maps.Equal(before.nodes, after.nodes) {
		return fmt.Errorf("control-plane node identities changed")
	}
	if !maps.Equal(before.votingMember, after.votingMember) {
		return fmt.Errorf("voting etcd member identities changed")
	}
	return nil
}

func captureControlPlane(ctx context.Context, oc *exutil.CLI, factory *etcdhelpers.EtcdClientFactoryImpl, expected int) controlPlaneSnapshot {
	var snapshot controlPlaneSnapshot
	o.Eventually(func() error {
		var err error
		snapshot, err = readControlPlane(ctx, oc, factory, expected)
		return err
	}).WithContext(ctx).WithTimeout(5*time.Minute).WithPolling(15*time.Second).Should(o.Succeed(), "could not observe the expected control-plane nodes and voting etcd members")
	g.GinkgoT().Logf("Observed %d control-plane node identities and %d voting etcd members", len(snapshot.nodes), len(snapshot.votingMember))
	return snapshot
}

func readControlPlane(ctx context.Context, oc *exutil.CLI, factory *etcdhelpers.EtcdClientFactoryImpl, expected int) (controlPlaneSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	snapshot := controlPlaneSnapshot{nodes: map[string]types.UID{}, votingMember: map[uint64]string{}}
	nodes, err := oc.AdminKubeClient().CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return snapshot, fmt.Errorf("failed to list control-plane nodes")
	}
	for _, node := range nodes.Items {
		_, arbiter := node.Labels["node-role.kubernetes.io/arbiter"]
		if !arbiter && isControlPlaneNode(node.Labels) {
			snapshot.nodes[node.Name] = node.UID
		}
	}
	if len(snapshot.nodes) != expected {
		return snapshot, fmt.Errorf("observed %d control-plane nodes; want %d", len(snapshot.nodes), expected)
	}

	client, closeClient, err := factory.NewEtcdClientWithContext(ctx)
	if err != nil {
		return snapshot, fmt.Errorf("failed to open an etcd client for the membership check")
	}
	defer closeClient()
	members, err := client.MemberList(ctx)
	if err != nil {
		return snapshot, fmt.Errorf("failed to list voting etcd members")
	}
	for _, member := range members.Members {
		if !member.IsLearner {
			snapshot.votingMember[member.ID] = member.Name
		}
	}
	if len(snapshot.votingMember) != expected {
		return snapshot, fmt.Errorf("observed %d voting etcd members; want %d", len(snapshot.votingMember), expected)
	}
	return snapshot, nil
}

func checkNodeCounts(ctx context.Context, oc *exutil.CLI, expected nodeCounts) error {
	nodes, err := oc.AdminKubeClient().CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list nodes for role counts")
	}

	return checkNodeRolesAndCounts(nodes.Items, expected)
}

func checkNodeRolesAndCounts(nodes []corev1.Node, expected nodeCounts) error {
	controlPlane, compute, arbiter, schedulable := 0, 0, 0, 0
	for _, node := range nodes {
		_, isArbiter := node.Labels["node-role.kubernetes.io/arbiter"]
		_, isWorker := node.Labels["node-role.kubernetes.io/worker"]
		switch {
		case isArbiter:
			arbiter++
		case isControlPlaneNode(node.Labels):
			controlPlane++
			if isWorker && !node.Spec.Unschedulable && nodeIsReady(node) {
				schedulable++
			}
		case isWorker:
			compute++
		default:
			return fmt.Errorf("a node has no control-plane, worker, or arbiter role")
		}
	}
	if controlPlane != expected.ControlPlaneNodes || compute != expected.ComputeNodes || arbiter != expected.ArbiterNodes || schedulable != expected.SchedulableControlPlaneNodes {
		return fmt.Errorf("node counts control-plane=%d compute=%d arbiter=%d schedulable-control-plane=%d; want %d/%d/%d/%d",
			controlPlane, compute, arbiter, schedulable, expected.ControlPlaneNodes, expected.ComputeNodes, expected.ArbiterNodes, expected.SchedulableControlPlaneNodes)
	}

	return nil
}

func checkEtcdHealthy(ctx context.Context, oc *exutil.CLI) error {
	etcd, err := oc.AdminOperatorClient().OperatorV1().Etcds().Get(ctx, etcdName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get etcd health conditions")
	}
	if available := v1helpers.FindOperatorCondition(etcd.Status.Conditions, etcdMembersAvailableCondition); available == nil || available.Status != operatorv1.ConditionTrue {
		return fmt.Errorf("etcd %s condition is not True: %s", etcdMembersAvailableCondition, conditionSummary(available))
	}
	if progressing := v1helpers.FindOperatorCondition(etcd.Status.Conditions, etcdMembersProgressingCondition); progressing == nil || progressing.Status != operatorv1.ConditionFalse {
		return fmt.Errorf("etcd %s condition is not False: %s", etcdMembersProgressingCondition, conditionSummary(progressing))
	}
	return nil
}

func nodeIsReady(node corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

func conditionSummary(condition *operatorv1.OperatorCondition) string {
	if condition == nil {
		return "missing"
	}
	return fmt.Sprintf("status=%s", condition.Status)
}

func isControlPlaneNode(labels map[string]string) bool {
	_, master := labels["node-role.kubernetes.io/master"]
	_, controlPlane := labels["node-role.kubernetes.io/control-plane"]
	return master || controlPlane
}

// These checks omit resource dumps and raw API errors from suite diagnostics.
func checkBaselineWorkloadReady(ctx context.Context, deployments appsclient.DeploymentInterface) error {
	deployment, err := deployments.Get(ctx, baselineWorkloadName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get baseline deployment")
	}
	if deployment.Spec.Replicas == nil || deployment.Status.AvailableReplicas != *deployment.Spec.Replicas {
		return fmt.Errorf("baseline deployment has not reached its requested replica count")
	}

	return nil
}

func checkNodeWorkloadReady(ctx context.Context, daemonSets appsclient.DaemonSetInterface, expectedNodes int) error {
	daemonSet, err := daemonSets.Get(ctx, nodeWorkloadName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get node workload daemonset")
	}

	status := daemonSet.Status
	if status.ObservedGeneration != daemonSet.Generation ||
		int(status.DesiredNumberScheduled) != expectedNodes ||
		int(status.CurrentNumberScheduled) != expectedNodes ||
		int(status.UpdatedNumberScheduled) != expectedNodes ||
		int(status.NumberReady) != expectedNodes ||
		int(status.NumberAvailable) != expectedNodes ||
		status.NumberMisscheduled != 0 {
		return fmt.Errorf("node workload daemonset has not reached %d ready pods on the target nodes", expectedNodes)
	}

	return nil
}

func waitForStandaloneInfrastructureReplicas(ctx context.Context, apps appsclient.AppsV1Interface, infrastructureReplicas int32, phase string) {
	g.GinkgoHelper()
	// The same deadline also bounds API calls made by the poll.
	const readinessTimeout = 5 * time.Minute
	ctx, cancel := context.WithTimeout(ctx, readinessTimeout)
	defer cancel()
	o.Eventually(func(ctx context.Context) error {
		return checkStandaloneInfrastructureReplicas(ctx, apps, infrastructureReplicas)
	}).WithContext(ctx).WithTimeout(readinessTimeout).WithPolling(10*time.Second).Should(o.Succeed(), "infrastructure workloads did not reach their expected readiness %s the transition", phase)
}

func checkStandaloneInfrastructureReplicas(ctx context.Context, apps appsclient.AppsV1Interface, infrastructureReplicas int32) error {
	for _, deployment := range []struct {
		namespace, name string
		replicas        int32
	}{
		{"openshift-ingress", "router-default", infrastructureReplicas},
		// Console follows the already-HA control plane on platform None.
		{"openshift-console", "console", 2},
	} {
		key := "Deployment " + deployment.namespace + "/" + deployment.name
		d, err := apps.Deployments(deployment.namespace).Get(ctx, deployment.name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("could not read %s", key)
		}
		if err := checkReadyReplicas(key, d.Generation, d.Status.ObservedGeneration, d.Spec.Replicas, d.Status.ReadyReplicas, deployment.replicas); err != nil {
			return err
		}
	}

	const monitoringNamespace = "openshift-monitoring"
	for _, name := range []string{"prometheus-k8s", "alertmanager-main"} {
		key := "StatefulSet " + monitoringNamespace + "/" + name
		s, err := apps.StatefulSets(monitoringNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("could not read %s", key)
		}
		if err := checkReadyReplicas(key, s.Generation, s.Status.ObservedGeneration, s.Spec.Replicas, s.Status.ReadyReplicas, infrastructureReplicas); err != nil {
			return err
		}
	}
	return nil
}

func checkReadyReplicas(workload string, generation, observedGeneration int64, desired *int32, ready, want int32) error {
	if observedGeneration != generation {
		return fmt.Errorf("%s has not observed generation %d", workload, generation)
	}
	if desired == nil {
		return fmt.Errorf("%s has no desired replica count", workload)
	}
	if *desired != want || ready != want {
		return fmt.Errorf("%s has %d desired and %d Ready replicas; want %d of each", workload, *desired, ready, want)
	}
	return nil
}

func checkOperatorsSettled(ctx context.Context, client configclient.ConfigV1Interface) error {
	operators, err := client.ClusterOperators().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list cluster operators")
	}

	unsettled := 0
	for _, operator := range operators.Items {
		conditions := map[configv1.ClusterStatusConditionType]configv1.ConditionStatus{}
		for _, condition := range operator.Status.Conditions {
			conditions[condition.Type] = condition.Status
		}
		if conditions[configv1.OperatorAvailable] != configv1.ConditionTrue ||
			conditions[configv1.OperatorDegraded] != configv1.ConditionFalse ||
			conditions[configv1.OperatorProgressing] != configv1.ConditionFalse {
			unsettled++
		}
	}
	if unsettled != 0 {
		return fmt.Errorf("%d cluster operators have not settled", unsettled)
	}

	return nil
}
