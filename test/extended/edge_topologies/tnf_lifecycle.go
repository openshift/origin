package edge_topologies

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/origin/test/extended/edge_topologies/utils"
	"github.com/openshift/origin/test/extended/edge_topologies/utils/apis"
	"github.com/openshift/origin/test/extended/etcd/helpers"
	exutil "github.com/openshift/origin/test/extended/util"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	nodeutil "k8s.io/kubernetes/pkg/util/node"
)

const (
	tnfNamespace       = "openshift-etcd"
	tnfGenerationLabel = "tnf.etcd.openshift.io/generation"
	tnfCompletedJob    = "tnf.etcd.openshift.io/completed-job"
	tnfCompletedAt     = "tnf.etcd.openshift.io/completed-at"
	tnfCompletedUID    = "tnf.etcd.openshift.io/completed-record-uid"
	tnfRequestTimeout  = 30 * time.Second
)

var _ = g.Describe("[sig-etcd][OCPFeatureGate:DualReplica][Suite:openshift/two-node][Serial][Disruptive] TNF lifecycle", func() {
	oc := exutil.NewCLI("tnf-lifecycle").AsAdmin()
	var nodes []corev1.Node

	g.BeforeEach(func() {
		utils.SkipIfNotTopology(oc, configv1.DualReplicaTopologyMode)
		utils.SkipIfClusterIsNotHealthy(oc, helpers.NewEtcdClientFactory(oc.KubeClient()))
		utils.SkipIfPacemakerHealthCheckBaselineNotReady(oc, func() error { return apis.ExpectPacemakerBaseline(oc) })
		list, err := utils.GetNodes(oc, utils.LabelNodeRoleControlPlane)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(list.Items).To(o.HaveLen(2))
		nodes = list.Items
		waitForTNFCompletion(oc, nodes...)
	})

	g.It("preserves completion after Job cleanup, CEO restart and executor changes [apigroup:operator.openshift.io]", func() {
		ctx := context.Background()
		record := waitForTNFCompletion(oc, nodes...)
		transition := tnfTransition(oc)
		o.Expect(transition.Status).To(o.Equal(operatorv1.ConditionTrue))
		jobs := oc.AdminKubeClient().BatchV1().Jobs(tnfNamespace)
		list, err := jobs.List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name in (tnf-setup-job,tnf-update-setup-job)"})
		o.Expect(err).NotTo(o.HaveOccurred())
		retained := map[string]types.UID{}
		for _, job := range list.Items {
			if job.Labels["app.kubernetes.io/name"] == "tnf-setup-job" || job.Labels[tnfGenerationLabel] == record.Labels[tnfGenerationLabel] {
				o.Expect(tnfJobComplete(&job)).To(o.BeTrue(), "only completed Jobs may be removed")
				o.Expect(deleteTNFJob(oc, &job)).To(o.Succeed())
			} else {
				retained[job.Name] = job.UID
			}
		}
		checkCompletion := func() error {
			current, err := latestTNFRecord(oc)
			if err != nil {
				return err
			}
			if current.UID != record.UID || !reflect.DeepEqual(current.Data, record.Data) || !reflect.DeepEqual(current.Annotations, record.Annotations) {
				return fmt.Errorf("completed generation changed after Job cleanup")
			}
			currentJobs, err := jobs.List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name in (tnf-setup-job,tnf-update-setup-job)"})
			if err != nil {
				return err
			}
			for _, job := range currentJobs.Items {
				if retained[job.Name] != job.UID {
					return fmt.Errorf("setup work replayed: %s", job.Name)
				}
			}
			o.Expect(tnfTransition(oc)).To(o.Equal(transition))
			return nil
		}
		g.By("Restarting CEO after removing completed setup and generation Jobs")
		_, err = runTNFOC(ctx, oc, "rollout", "restart", "deployment/etcd-operator", "-n", "openshift-etcd-operator", "--request-timeout=30s")
		o.Expect(err).NotTo(o.HaveOccurred())
		rolloutCtx, cancelRollout := context.WithTimeout(ctx, 5*time.Minute)
		defer cancelRollout()
		rollout, _, _, err := oc.Run("rollout").Args("status", "deployment/etcd-operator", "-n", "openshift-etcd-operator", "--timeout=5m").Background()
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(waitForTNFCommand(rolloutCtx, rollout)).To(o.Succeed())
		// Restart before stopping a kubelet so it can terminate the previous operator Pod.
		g.By("Changing executor eligibility without changing desired membership")
		g.DeferCleanup(func() {
			o.Expect(utils.IsClusterHealthyWithTimeout(oc, clusterOperatorStabilizationTimeout)).To(o.Succeed())
		})
		releaseKubelet := holdTNFKubelet(oc, nodes[0], nodes[1])
		o.Consistently(checkCompletion, time.Minute, utils.FiveSecondPollInterval).Should(o.Succeed())
		releaseKubelet()
		o.Eventually(func() bool { return utils.IsNodeReady(oc, nodes[0].Name) }, 5*time.Minute, utils.FiveSecondPollInterval).Should(o.BeTrue())

		g.By("Re-running after-setup with only the durable completion proof")
		after, err := jobs.List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=tnf-after-setup-job,node=" + string(nodes[0].UID)})
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(after.Items).To(o.HaveLen(1))
		o.Expect(tnfJobComplete(&after.Items[0])).To(o.BeTrue())
		o.Expect(deleteTNFJob(oc, &after.Items[0])).To(o.Succeed())
		o.Eventually(func() error {
			if err := checkCompletion(); err != nil {
				return o.StopTrying("completion was lost").Wrap(err)
			}
			current, err := jobs.Get(ctx, after.Items[0].Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if current.UID == after.Items[0].UID || !tnfJobComplete(current) {
				return fmt.Errorf("waiting for after-setup to finish without setup Jobs")
			}
			return nil
		}, 10*time.Minute, utils.FiveSecondPollInterval).Should(o.Succeed())
		o.Expect(checkCompletion()).To(o.Succeed())
	})
})

func latestTNFRecord(oc *exutil.CLI) (*corev1.ConfigMap, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tnfRequestTimeout)
	defer cancel()
	list, err := oc.AdminKubeClient().CoreV1().ConfigMaps(tnfNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=tnf-update-setup"})
	if err != nil {
		return nil, err
	}
	var latest *corev1.ConfigMap
	var number int64
	for i := range list.Items {
		var snapshot struct{ Generation int64 }
		if err := json.Unmarshal([]byte(list.Items[i].Data["config.json"]), &snapshot); err != nil {
			return nil, err
		}
		if snapshot.Generation > number {
			latest, number = &list.Items[i], snapshot.Generation
		}
	}
	if latest == nil {
		return nil, fmt.Errorf("no TNF generation record")
	}
	return latest, nil
}

func tnfRecordMatches(cm *corev1.ConfigMap, nodes ...corev1.Node) bool {
	var snapshot struct{ Nodes []struct{ Name, UID string } }
	if json.Unmarshal([]byte(cm.Data["config.json"]), &snapshot) != nil || len(snapshot.Nodes) != len(nodes) {
		return false
	}
	for _, node := range nodes {
		if !slices.ContainsFunc(snapshot.Nodes, func(n struct{ Name, UID string }) bool { return n.Name == node.Name && n.UID == string(node.UID) }) {
			return false
		}
	}
	return true
}

func waitForTNFCompletion(oc *exutil.CLI, nodes ...corev1.Node) *corev1.ConfigMap {
	var record *corev1.ConfigMap
	o.Eventually(func() error {
		cm, err := latestTNFRecord(oc)
		if err != nil {
			return err
		}
		if !tnfRecordMatches(cm, nodes...) || cm.Annotations[tnfCompletedAt] == "" || cm.Annotations[tnfCompletedUID] != string(cm.UID) || cm.Annotations[tnfCompletedJob] == "" {
			return fmt.Errorf("waiting for matching completed TNF generation")
		}
		record = cm
		return nil
	}, 15*time.Minute, utils.FiveSecondPollInterval).Should(o.Succeed())
	return record
}

func tnfJobComplete(job *batchv1.Job) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue
	})
}

func deleteTNFJob(oc *exutil.CLI, job *batchv1.Job) error {
	policy := metav1.DeletePropagationBackground
	return oc.AdminKubeClient().BatchV1().Jobs(tnfNamespace).Delete(context.Background(), job.Name, metav1.DeleteOptions{PropagationPolicy: &policy, Preconditions: &metav1.Preconditions{UID: &job.UID}})
}

func tnfTransition(oc *exutil.CLI) operatorv1.OperatorCondition {
	etcd, err := oc.AdminOperatorClient().OperatorV1().Etcds().Get(context.Background(), "cluster", metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	for _, condition := range etcd.Status.Conditions {
		if condition.Type == "ExternalEtcdHasCompletedTransition" {
			return condition
		}
	}
	g.Fail("external etcd transition condition is missing")
	return operatorv1.OperatorCondition{}
}

func holdTNFKubelet(oc *exutil.CLI, target, survivor corev1.Node) func() {
	// Resolve before disruption so a failed lookup cannot select an external fallback image.
	image, err := exutil.SearchLatestImage(oc, "tools")
	o.Expect(err).NotTo(o.HaveOccurred())
	runPCS := func(args ...string) (string, error) {
		command := []string{"debug", "node/" + survivor.Name, "-n", "default", "--image=" + image, "--", "chroot", "/host", "pcs"}
		return runTNFOC(context.Background(), oc, append(command, args...)...)
	}
	released := false
	release := func() {
		if !released {
			// pcs resource clear ignores bans for members already removed from the CIB.
			o.Eventually(func() error {
				_, err := runPCS("constraint", "remove", "cli-ban-kubelet-clone-on-"+target.Name)
				return err
			}, 3*time.Minute, utils.FiveSecondPollInterval).Should(o.Succeed())
			released = true
		}
	}
	g.DeferCleanup(release)
	output, err := runPCS("resource", "ban", "kubelet-clone", target.Name)
	o.Expect(err).NotTo(o.HaveOccurred(), output)
	o.Eventually(func() bool {
		node, err := oc.AdminKubeClient().CoreV1().Nodes().Get(context.Background(), target.Name, metav1.GetOptions{})
		return err == nil && !nodeutil.IsNodeReady(node)
	}, 5*time.Minute, utils.FiveSecondPollInterval).Should(o.BeTrue())
	return release
}
