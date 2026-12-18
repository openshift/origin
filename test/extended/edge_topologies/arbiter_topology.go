package edge_topologies

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	v1 "github.com/openshift/api/config/v1"
	"github.com/openshift/origin/test/extended/edge_topologies/utils"
	exutil "github.com/openshift/origin/test/extended/util"
	"github.com/openshift/origin/test/extended/util/image"
	appv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	kapierror "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
)

var expectedPodsByPlatform = map[v1.PlatformType]map[string]int{
	v1.BareMetalPlatformType: {
		"openshift-cluster-node-tuning-operator": 1,
		"openshift-dns":                          1,
		"openshift-etcd":                         2,
		"openshift-image-registry":               1,
		"openshift-kni-infra":                    1,
		"openshift-machine-config-operator":      2,
		"openshift-monitoring":                   1,
		"openshift-multus":                       3,
		"openshift-network-diagnostics":          1,
		"openshift-network-operator":             1,
		"openshift-ovn-kubernetes":               1,
	},
	v1.NonePlatformType: {
		"openshift-cluster-node-tuning-operator": 1,
		"openshift-dns":                          1,
		"openshift-etcd":                         2,
		"openshift-image-registry":               1,
		"openshift-machine-config-operator":      2,
		"openshift-monitoring":                   1,
		"openshift-multus":                       3,
		"openshift-network-diagnostics":          1,
		"openshift-network-operator":             1,
		"openshift-ovn-kubernetes":               1,
	},
}

// expectedPods is set at runtime based on the detected platform type
var expectedPods map[string]int
var expectedPodsOnce sync.Once

func countArbiterPodsByNamespace(pods []corev1.Pod) map[string]int {
	counts := map[string]int{}
	for _, pod := range pods {
		if strings.HasPrefix(pod.Namespace, "e2e-") || strings.HasPrefix(pod.Namespace, "openshift-e2e-") {
			continue
		}
		counts[pod.Namespace]++
	}
	return counts
}

func initExpectedPods(oc *exutil.CLI) {
	expectedPodsOnce.Do(func() {
		infra, err := oc.AdminConfigClient().ConfigV1().Infrastructures().Get(context.Background(), "cluster", metav1.GetOptions{})
		o.Expect(err).To(o.BeNil(), "Expected to retrieve infrastructure details without error")

		var ok bool
		expectedPods, ok = expectedPodsByPlatform[infra.Status.PlatformStatus.Type]
		o.Expect(ok).To(o.BeTrue(), "Expected to find expected pods for platform %s", infra.Status.PlatformStatus.Type)
	})
}

var _ = g.Describe("[sig-node][apigroup:config.openshift.io][OCPFeatureGate:HighlyAvailableArbiter] expected Master and Arbiter node counts", g.Label("OCPFeatureGate:HighlyAvailableArbiter", "apigroup:config.openshift.io", "sig-node"), func() {
	defer g.GinkgoRecover()
	oc := exutil.NewCLIWithoutNamespace("")

	g.BeforeEach(func() {
		utils.SkipIfNotTopology(oc, v1.HighlyAvailableArbiterMode)
	})

	g.It("Should validate that there are Master and Arbiter nodes as specified in the cluster", func() {
		g.By("Counting nodes dynamically based on labels")
		// TODO: instead of manually comparing 2 with mcp node count we want to get the number from install config and compare it with mcp count
		// yaml comparation
		const (
			expectedMasterNodes  = 2
			expectedArbiterNodes = 1
		)
		masterNodes, err := utils.GetNodes(oc, utils.LabelNodeRoleControlPlane)
		o.Expect(err).To(o.BeNil(), "Expected to retrieve Master nodes without error")
		o.Expect(len(masterNodes.Items)).To(o.Equal(expectedMasterNodes))

		arbiterNodes, err := utils.GetNodes(oc, utils.LabelNodeRoleArbiter)
		o.Expect(err).To(o.BeNil(), "Expected to retrieve Arbiter nodes without error")
		o.Expect(len(arbiterNodes.Items)).To(o.Equal(expectedArbiterNodes))
	})
})

var _ = g.Describe("[sig-node][apigroup:config.openshift.io][OCPFeatureGate:HighlyAvailableArbiter] required pods on the Arbiter node", g.Label("OCPFeatureGate:HighlyAvailableArbiter", "apigroup:config.openshift.io", "sig-node"), func() {
	defer g.GinkgoRecover()

	oc := exutil.NewCLIWithoutNamespace("")

	g.BeforeEach(func() {
		utils.SkipIfNotTopology(oc, v1.HighlyAvailableArbiterMode)
		initExpectedPods(oc)
	})
	g.It("Should verify that the correct number of pods are running on the Arbiter node", func() {
		g.By("Retrieving the Arbiter node name")
		nodes, err := utils.GetNodes(oc, utils.LabelNodeRoleArbiter)
		o.Expect(err).To(o.BeNil(), "Expected to retrieve nodes without error")
		o.Expect(len(nodes.Items)).To(o.Equal(1))
		g.By("by comparing pod counts")
		countedPods := map[string]int{}
		for _, node := range nodes.Items {
			pods, err := oc.AdminKubeClient().CoreV1().Pods("").List(context.Background(), metav1.ListOptions{
				FieldSelector: fmt.Sprintf("spec.nodeName=%s,status.phase=Running", node.Name),
			})
			o.Expect(err).To(o.BeNil(), "Expected to retrieve pods without error")
			for namespace, count := range countArbiterPodsByNamespace(pods.Items) {
				countedPods[namespace] += count
			}
		}
		o.Expect(countedPods).To(o.Equal(expectedPods), "Expected the max number of running pods on the Arbiter node")
	})
})

var _ = g.Describe("[sig-apps][apigroup:apps.openshift.io][OCPFeatureGate:HighlyAvailableArbiter] Deployments on HighlyAvailableArbiterMode topology", g.Label("OCPFeatureGate:HighlyAvailableArbiter", "apigroup:apps.openshift.io", "sig-apps"), func() {
	defer g.GinkgoRecover()

	oc := exutil.NewCLI("arbiter-pod-validation").SetManagedNamespace().AsAdmin()
	g.BeforeEach(func() {
		utils.SkipIfNotTopology(oc, v1.HighlyAvailableArbiterMode)
	})

	g.It("should be created on arbiter nodes when arbiter node is selected", func() {
		g.By("Waiting for Arbiter node to become Ready")
		var arbiterNodeName string
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 300*time.Second, true, func(ctx context.Context) (done bool, err error) {
			arbiterNodes, err := oc.AdminKubeClient().CoreV1().Nodes().List(context.Background(), metav1.ListOptions{
				LabelSelector: utils.LabelNodeRoleArbiter,
			})
			if kapierror.IsTimeout(err) {
				return false, nil
			} else if err != nil {
				return false, err
			}
			if len(arbiterNodes.Items) == 0 {
				return false, nil
			}
			// We only need the name of one arbiter node
			for _, node := range arbiterNodes.Items {
				arbiterNodeName = node.Name
				break
			}
			return true, err
		})

		o.Expect(err).To(o.BeNil(), "Error getting arbiter node list")
		o.Expect(arbiterNodeName).NotTo(o.BeEmpty(), "Arbiter node name should not be empty")

		g.By("Creating an Arbiter deployment (on Arbiter node)")
		_, err = createArbiterDeployment(oc, arbiterNodeName)
		o.Expect(err).To(o.BeNil(), "Expected Arbiter busybox deployment creation to succeed")

		g.By("Validating Arbiter deployment")
		arbiterSelector, err := labels.Parse("app=busybox-arbiter")
		o.Expect(err).To(o.BeNil(), "Expected to parse Arbiter label selector without error")

		arbiterPods, err := exutil.WaitForPods(oc.AdminKubeClient().CoreV1().Pods(oc.Namespace()), arbiterSelector, isPodRunning, 1, time.Second*300)
		o.Expect(err).To(o.BeNil(), "Expected Arbiter pods to be running")
		o.Expect(len(arbiterPods)).To(o.Equal(1), "Expected exactly one Arbiter pod to be running on Arbiter node")

		arbiterPod, err := oc.AdminKubeClient().CoreV1().Pods(oc.Namespace()).Get(context.Background(), arbiterPods[0], metav1.GetOptions{})
		o.Expect(err).To(o.BeNil(), "Expected to retrieve Arbiter pod without error")
		o.Expect(arbiterPod.Spec.NodeName).To(o.Equal(arbiterNodeName), "Expected Arbiter deployment to run on Arbiter node")
	})

	g.It("should not run on Arbiter node when no node selected", func() {
		ctx := context.Background()
		g.By("Retrieving Arbiter nodes")
		arbiterNodes, err := oc.AdminKubeClient().CoreV1().Nodes().List(ctx, metav1.ListOptions{
			LabelSelector: utils.LabelNodeRoleArbiter,
		})
		o.Expect(err).To(o.BeNil(), "Expected to retrieve Arbiter nodes without error")
		o.Expect(len(arbiterNodes.Items)).To(o.Equal(1), "Expected to find one Arbiter node")

		// Create a map for Arbiter nodes
		arbiterNodesMap := make(map[string]struct{})
		for _, node := range arbiterNodes.Items {
			arbiterNodesMap[node.Name] = struct{}{}
		}

		g.By("Creating a Normal deployment")
		_, err = createNormalDeployment(oc)
		o.Expect(err).To(o.BeNil(), "Expected busybox deployment creation to succeed")

		g.By("Validating Normal deployment does not run on Arbiter nodes")
		normalSelector, err := labels.Parse("app=busybox-not-arbiter")
		o.Expect(err).To(o.BeNil(), "Expected to parse label selector without error")

		normalPods, err := exutil.WaitForPods(oc.AdminKubeClient().CoreV1().Pods(oc.Namespace()), normalSelector, isPodRunning, 1, time.Second*300)
		o.Expect(err).To(o.BeNil(), "Expected Normal pods to be running")
		o.Expect(len(normalPods)).To(o.Equal(1), "Expected exactly one Normal pod to be running")

		var pod *corev1.Pod
		err = wait.PollUntilContextTimeout(ctx, 1*time.Second, 300*time.Second, true, func(ctx context.Context) (done bool, err error) {
			pod, err = oc.AdminKubeClient().CoreV1().Pods(oc.Namespace()).Get(ctx, normalPods[0], metav1.GetOptions{})
			if kapierror.IsTimeout(err) {
				return false, nil
			}
			return true, err
		})
		o.Expect(err).To(o.BeNil(), "Expected to retrieve Normal pod without error")

		_, existsOnArbiter := arbiterNodesMap[pod.Spec.NodeName]
		o.Expect(existsOnArbiter).To(o.BeFalse(), "Expected pod to NOT be running on an Arbiter node")
	})
})

var _ = g.Describe("[sig-apps][apigroup:apps.openshift.io][OCPFeatureGate:HighlyAvailableArbiter] Evaluate DaemonSet placement in HighlyAvailableArbiterMode topology", g.Label("OCPFeatureGate:HighlyAvailableArbiter", "apigroup:apps.openshift.io", "sig-apps"), func() {
	defer g.GinkgoRecover()
	oc := exutil.NewCLI("daemonset-pod-validation").SetManagedNamespace().AsAdmin()

	g.BeforeEach(func() {
		utils.SkipIfNotTopology(oc, v1.HighlyAvailableArbiterMode)
	})

	g.It("should not create a DaemonSet on the Arbiter node", func() {
		g.By("Retrieving the Arbiter node")
		arbiterNodes, err := oc.AdminKubeClient().CoreV1().Nodes().List(context.Background(), metav1.ListOptions{
			LabelSelector: utils.LabelNodeRoleArbiter,
		})
		o.Expect(err).To(o.BeNil(), "Expected to retrieve Arbiter node without error")
		o.Expect(len(arbiterNodes.Items)).To(o.BeNumerically(">", 0), "Expected at least one Arbiter node")

		arbiterNodeName := arbiterNodes.Items[0].Name

		g.By("Creating a DaemonSet deployment")
		_, err = createDaemonSetDeployment(oc)
		o.Expect(err).To(o.BeNil(), "Expected DaemonSet deployment creation to succeed")

		g.By("Waiting for DaemonSet pods to reach Running state")
		daemonSetSelector, err := labels.Parse("app=busybox-daemon")
		o.Expect(err).To(o.BeNil(), "Expected to parse DaemonSet label selector without error")

		allNodes, err := utils.GetNodes(oc, utils.AllNodes)
		o.Expect(err).To(o.BeNil(), "Expected to list all nodes")

		arbiterCount := len(arbiterNodes.Items)
		schedulableNodes := len(allNodes.Items) - arbiterCount

		daemonSetPods, err := exutil.WaitForPods(oc.AdminKubeClient().CoreV1().Pods(oc.Namespace()), daemonSetSelector, isPodRunning, schedulableNodes, time.Second*300)
		o.Expect(err).To(o.BeNil(), "Expected DaemonSet pods to be running")
		o.Expect(len(daemonSetPods)).To(o.Equal(schedulableNodes), "Expected exactly %v DaemonSet pods to be running", schedulableNodes)

		g.By("Validating that DaemonSet pods are NOT scheduled on the Arbiter node")

		ctx := context.TODO()
		for _, podName := range daemonSetPods {
			var pod *corev1.Pod
			err := wait.PollUntilContextTimeout(ctx, 1*time.Second, 300*time.Second, true, func(ctx context.Context) (done bool, err error) {
				pod, err = oc.AdminKubeClient().CoreV1().Pods(oc.Namespace()).Get(context.Background(), podName, metav1.GetOptions{})
				if kapierror.IsTimeout(err) {
					return false, nil
				}
				return true, err
			})
			o.Expect(err).To(o.BeNil(), "Expected to retrieve DaemonSet pod without error")

			o.Expect(pod.Spec.NodeName).NotTo(o.Equal(arbiterNodeName),
				fmt.Sprintf("DaemonSet pod (%s/%s) should NOT be scheduled on the Arbiter node", pod.Namespace, pod.Name))
		}
	})
})

var _ = g.Describe("[sig-etcd][apigroup:config.openshift.io][OCPFeatureGate:HighlyAvailableArbiter] Ensure etcd health and quorum in HighlyAvailableArbiterMode", g.Label("OCPFeatureGate:HighlyAvailableArbiter", "apigroup:config.openshift.io", "sig-etcd"), func() {
	defer g.GinkgoRecover()
	oc := exutil.NewCLIWithoutNamespace("").AsAdmin()

	g.BeforeEach(func() {
		utils.SkipIfNotTopology(oc, v1.HighlyAvailableArbiterMode)
	})

	g.It("should have all etcd pods running and quorum met", func() {
		g.By("Retrieving and validating etcd pods")

		const (
			namespace     = "openshift-etcd"
			labelSelector = "app=etcd"
			expectedPods  = 3
		)

		etcdPods, err := oc.AdminKubeClient().CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{
			LabelSelector: labelSelector,
		})
		o.Expect(err).To(o.BeNil(), "Expected to retrieve etcd pods without error")
		o.Expect(len(etcdPods.Items)).To(o.Equal(expectedPods), "Expected exactly %d etcd pods in the 2-node + 1 arbiter cluster", expectedPods)

		// Ensure each etcd pod is running
		for _, pod := range etcdPods.Items {
			o.ExpectWithOffset(1, pod.Status.Phase).To(o.Equal(corev1.PodRunning),
				fmt.Sprintf("Expected etcd pod %s to be in Running state", pod.Name))
		}

		g.By("Checking etcd ClusterOperator Status")
		etcdOperator, err := oc.AdminConfigClient().ConfigV1().ClusterOperators().Get(context.Background(), "etcd", metav1.GetOptions{})
		o.Expect(err).To(o.BeNil(), "Expected to retrieve etcd ClusterOperator without error")

		g.By("Verifying ClusterOperator conditions for Availability and Degradation")
		o.Expect(utils.IsClusterOperatorAvailable(etcdOperator)).To(o.BeTrue(), "Expected etcd operator to be available, indicating quorum is met")
		o.Expect(utils.IsClusterOperatorDegraded(etcdOperator)).To(o.BeFalse(), "Expected etcd operator not to be degraded")
	})
})

func createNormalDeployment(oc *exutil.CLI) (*appv1.Deployment, error) {
	var replicas int32 = 1

	container := containerSpec()
	deployment := &appv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "busybox-deployment-not-arbiter",
			Namespace: oc.Namespace(),
		},
		Spec: appv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "busybox-not-arbiter"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "busybox-not-arbiter"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{container},
				},
			},
		},
	}

	return oc.KubeClient().AppsV1().
		Deployments(oc.Namespace()).
		Create(context.Background(), deployment, metav1.CreateOptions{})
}

func createArbiterDeployment(oc *exutil.CLI, arbiterNodeName string) (*appv1.Deployment, error) {
	var replicas int32 = 1

	container := containerSpec()

	deployment := &appv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "busybox-deployment-arbiter",
			Namespace: oc.Namespace(),
		},
		Spec: appv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "busybox-arbiter"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "busybox-arbiter"},
				},
				Spec: corev1.PodSpec{
					NodeName:   arbiterNodeName,
					Containers: []corev1.Container{container},
				},
			},
		},
	}

	return oc.KubeClient().AppsV1().
		Deployments(oc.Namespace()).
		Create(context.Background(), deployment, metav1.CreateOptions{})
}

func containerSpec() corev1.Container {
	return corev1.Container{
		Name:    "busybox",
		Image:   image.ShellImage(),
		Command: []string{"sleep", "3600"},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("20m"),
				corev1.ResourceMemory: resource.MustParse("50Mi"),
			},
		},
	}
}

func createDaemonSetDeployment(oc *exutil.CLI) (*appv1.DaemonSet, error) {
	container := containerSpec()

	daemonSet := &appv1.DaemonSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps/v1",
			Kind:       "DaemonSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "busybox-daemon",
			Namespace: oc.Namespace(),
		},
		Spec: appv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "busybox-daemon"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "busybox-daemon"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{container},
				},
			},
		},
	}

	return oc.KubeClient().AppsV1().
		DaemonSets(oc.Namespace()).
		Create(context.Background(), daemonSet, metav1.CreateOptions{})
}

func isPodRunning(pod corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning
}
