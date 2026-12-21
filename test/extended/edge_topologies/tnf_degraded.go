package edge_topologies

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	machineconfigv1 "github.com/openshift/api/machineconfiguration/v1"
	machineconfigclient "github.com/openshift/client-go/machineconfiguration/clientset/versioned"
	"github.com/openshift/origin/test/extended/edge_topologies/utils"
	"github.com/openshift/origin/test/extended/edge_topologies/utils/services"
	"github.com/openshift/origin/test/extended/util/image"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	exutil "github.com/openshift/origin/test/extended/util"
)

const (
	pdbLabelKey       = "app"
	pdbLabelValue     = "pdb-demo"
	pdbDeploymentName = "pdb-demo-deployment"
	pdbName           = "pdb-demo"
	rebootTestMCName  = "99-master-tnf-degraded-reboot-block-test"
	rebootTestMCFile  = "/etc/tnf-degraded-reboot-block-test"
	tlsCrtKey         = "tls.crt"
)

var _ = g.Describe("[sig-apps][OCPFeatureGate:DualReplica][Suite:openshift/two-node] [Degraded] Two Node Fencing behavior in degraded mode", g.Label("OCPFeatureGate:DualReplica", "sig-apps"), func() {
	oc := exutil.NewCLI("tnf-degraded").AsAdmin()

	g.BeforeEach(func() {
		utils.EnsureTNFDegradedOrSkip(oc)
	})

	g.It("should allow a single eviction and block the second when PDB minAvailable=1 [apigroup:policy]", g.Label("apigroup:policy"), func() {
		ctx := context.Background()
		kubeClient := oc.AdminKubeClient()

		ns := oc.Namespace()
		labels := map[string]string{pdbLabelKey: pdbLabelValue}
		selector := fmt.Sprintf("%s=%s", pdbLabelKey, pdbLabelValue)

		// Deployment with 2 pause pods
		deploy, err := createPauseDeployment(ctx, kubeClient, ns, pdbDeploymentName, 2, labels)
		o.Expect(err).NotTo(o.HaveOccurred())

		err = exutil.WaitForDeploymentReadyWithTimeout(oc, deploy.Name, ns, -1, 3*time.Minute)
		o.Expect(err).NotTo(o.HaveOccurred(), "deployment did not reach 2 available replicas")

		// PDB minAvailable=1
		pdb, err := createPDBMinAvailable(ctx, kubeClient, ns, pdbName, labels, 1)
		o.Expect(err).NotTo(o.HaveOccurred())

		// Wait for disruptionsAllowed=1
		err = waitForPDBDisruptionsAllowed(ctx, kubeClient, ns, pdb.Name, 1, 2*time.Minute)
		o.Expect(err).NotTo(o.HaveOccurred(), "PDB did not report disruptionsAllowed=1")

		pods, err := kubeClient.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
			LabelSelector: selector,
		})
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(len(pods.Items)).To(o.Equal(2), "expected exactly 2 pods before first eviction")

		firstPod := &pods.Items[0]
		secondPod := &pods.Items[1]

		// Evict first pod should succeed  and wait for PDB to consume
		err = evictPod(ctx, kubeClient, firstPod)
		o.Expect(err).NotTo(o.HaveOccurred(), "first eviction should succeed")

		err = waitForPDBDisruptionsAllowed(ctx, kubeClient, ns, pdb.Name, 0, 2*time.Minute)
		o.Expect(err).NotTo(o.HaveOccurred(), "PDB did not update disruptionsAllowed=0 after first eviction")

		// Evict second original pod, should be blocked with 429
		err = evictPod(ctx, kubeClient, secondPod)
		o.Expect(err).To(o.HaveOccurred(), "second eviction should be blocked by PDB")

		statusErr, ok := err.(*apierrs.StatusError)
		o.Expect(ok).To(o.BeTrue(), "expected StatusError on blocked eviction")
		o.Expect(statusErr.Status().Code).To(o.Equal(int32(429)), "expected HTTP 429 Too Many Requests for second eviction")

		// PDB disruptionsAllowed must be 0
		currentPDB, err := kubeClient.PolicyV1().PodDisruptionBudgets(ns).Get(ctx, pdb.Name, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(currentPDB.Status.DisruptionsAllowed).To(o.Equal(int32(0)), "expected disruptionsAllowed=0 after second eviction attempt")
	})

	g.It("should block a reboot-required MachineConfig rollout on the remaining master [Serial] [apigroup:machineconfiguration.openshift.io]", g.Label("Serial", "apigroup:machineconfiguration.openshift.io"), g.Serial, func() {
		ctx := context.Background()
		kubeClient := oc.AdminKubeClient()
		ns := oc.Namespace()
		mcoClient := machineconfigclient.NewForConfigOrDie(oc.AdminConfig())

		masterNode, err := utils.GetReadyMasterNode(ctx, oc)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to find a Ready master node")

		originalBootID := masterNode.Status.NodeInfo.BootID
		originalUnschedulable := masterNode.Spec.Unschedulable

		// Capture current master MachineConfigPool state so we can assert it never progresses
		masterMCP, err := mcoClient.MachineconfigurationV1().MachineConfigPools().Get(ctx, "master", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to get master MachineConfigPool")

		originalConfigName := masterMCP.Status.Configuration.Name

		// Create a small reboot-required MachineConfig targeting master
		ignFileContents := fmt.Sprintf(" reboot-block test namespace=%s", ns)

		testMC := newMasterRebootRequiredMachineConfig(rebootTestMCName, rebootTestMCFile, ignFileContents)

		g.By(fmt.Sprintf("creating reboot-required MachineConfig %q for master pool", rebootTestMCName))
		_, err = mcoClient.MachineconfigurationV1().MachineConfigs().Create(ctx, testMC, metav1.CreateOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to create test MachineConfig")

		// Cleanup
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			_ = mcoClient.MachineconfigurationV1().MachineConfigs().Delete(
				cleanupCtx,
				rebootTestMCName,
				metav1.DeleteOptions{},
			)
		}()

		g.By("observing (node safety + MCP blockage)")

		observationWindow := 3 * time.Minute

		err = observeTNFDegradedWindow(
			ctx,
			kubeClient,
			mcoClient,
			masterNode.Name,
			originalBootID,
			originalUnschedulable,
			originalConfigName,
			observationWindow,
		)

		o.Expect(err).NotTo(o.HaveOccurred(), "behavior was not enforced correctly")
	})
},
)

var _ = g.Describe("[sig-apps][Suite:openshift/two-node] [Degraded] Two Node Fencing behavior in degraded mode", g.Label("sig-apps"), func() {
	oc := exutil.NewCLI("tnf-degraded").AsAdmin()

	g.BeforeEach(func() {
		utils.EnsureTNFDegradedOrSkip(oc)
	})

	g.It("should rotate etcd serving certs for the remaining master [Serial] [apigroup:operator.openshift.io]", g.Label("Serial", "apigroup:operator.openshift.io"), g.Serial, func() {
		ctx := context.Background()
		kubeClient := oc.AdminKubeClient()

		g.By("finding the remaining Ready master node")
		masterNode, err := utils.GetReadyMasterNode(ctx, oc)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to find Ready master")
		masterName := masterNode.Name

		servingName := fmt.Sprintf("etcd-serving-%s", masterName)

		g.By(fmt.Sprintf("capturing current etcd serving cert secret %q", servingName))
		servingBefore, err := kubeClient.CoreV1().Secrets(services.EtcdNamespace).Get(ctx, servingName, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())

		originalResourceVersion := servingBefore.ResourceVersion
		originalCert, ok := servingBefore.Data[tlsCrtKey]
		o.Expect(ok).To(o.BeTrue(), "etcd serving secret %q is missing %s data", servingName, tlsCrtKey)
		o.Expect(len(originalCert)).NotTo(o.BeZero(), "etcd serving secret %q has empty tls.crt data", servingName)

		g.By("deleting the etcd serving cert secret to trigger regeneration in degraded mode")
		err = kubeClient.CoreV1().Secrets(services.EtcdNamespace).Delete(ctx, servingName, metav1.DeleteOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("waiting for the etcd serving cert secret to be recreated with new data")
		var servingAfter *corev1.Secret

		err = wait.PollUntilContextTimeout(ctx, utils.SecretRecreationInterval, utils.SecretRecreationTimeout, true, func(ctx context.Context) (bool, error) {
			s, err := kubeClient.CoreV1().Secrets(services.EtcdNamespace).Get(ctx, servingName, metav1.GetOptions{})
			if apierrs.IsNotFound(err) {
				// Secret not yet recreated
				return false, nil
			}
			if err != nil {
				return false, err
			}
			servingAfter = s

			// We expect the operator to reconcile and write a new Secret object.
			if servingAfter.ResourceVersion == originalResourceVersion {
				return false, nil
			}

			// We expect the serving certificate bytes to change.
			rotatedCert, ok := servingAfter.Data[tlsCrtKey]
			if !ok || len(rotatedCert) == 0 {
				return false, fmt.Errorf("etcd serving secret %q is missing %s data after regeneration", servingName, tlsCrtKey)
			}
			if bytes.Equal(rotatedCert, originalCert) {
				return false, nil
			}

			return true, nil
		})
		o.Expect(err).NotTo(o.HaveOccurred(), "etcd serving cert secret did not rotate")
	})
},
)

// HELPERS
func createPauseDeployment(
	ctx context.Context,
	client kubernetes.Interface,
	ns, name string,
	replicas int32,
	labels map[string]string,
) (*appsv1.Deployment, error) {
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "busy-work",
							Image: image.ShellImage(),
							Command: []string{
								"/bin/bash",
								"-c",
								`while true; do echo "Busy working, cycling through the ones and zeros"; sleep 5; done`,
							},
						},
					},
				},
			},
		},
	}

	return client.AppsV1().Deployments(ns).Create(ctx, deploy, metav1.CreateOptions{})
}

func createPDBMinAvailable(
	ctx context.Context,
	client kubernetes.Interface,
	ns, name string,
	labels map[string]string,
	minAvailable int,
) (*policyv1.PodDisruptionBudget, error) {
	pdb := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromInt(minAvailable)),
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
		},
	}
	return client.PolicyV1().PodDisruptionBudgets(ns).Create(ctx, pdb, metav1.CreateOptions{})
}

func waitForPDBDisruptionsAllowed(
	ctx context.Context,
	client kubernetes.Interface,
	namespace, name string,
	expected int32,
	timeout time.Duration,
) error {
	interval := 2 * time.Second

	return wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		pdb, err := client.PolicyV1().PodDisruptionBudgets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if pdb.Generation != pdb.Status.ObservedGeneration {
			return false, nil
		}
		return pdb.Status.DisruptionsAllowed == expected, nil
	})
}

func evictPod(
	ctx context.Context,
	client kubernetes.Interface,
	pod *corev1.Pod,
) error {
	eviction := &policyv1.Eviction{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "policy/v1",
			Kind:       "Eviction",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.Name,
			Namespace: pod.Namespace,
		},
	}
	return client.CoreV1().Pods(pod.Namespace).EvictV1(ctx, eviction)
}

func newMasterRebootRequiredMachineConfig(name, path, contents string) *machineconfigv1.MachineConfig {
	encoded := base64.StdEncoding.EncodeToString([]byte(contents))

	ignJSON := fmt.Sprintf(`{
  "ignition": { "version": "3.2.0" },
  "storage": {
    "files": [{
      "path": "%s",
      "mode": 420,
      "overwrite": true,
      "contents": {
        "source": "data:text/plain;base64,%s"
      }
    }]
  }
}`, path, encoded)

	return &machineconfigv1.MachineConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"machineconfiguration.openshift.io/role": "master",
			},
		},
		Spec: machineconfigv1.MachineConfigSpec{
			Config: k8sruntime.RawExtension{
				Raw: []byte(ignJSON),
			},
		},
	}
}

// We don't use PollUntilContextTimeout here because it treats timeout as an error.
// we implement our own loop where only real reboot/drain/API/MCP errors fail the test.
func observeTNFDegradedWindow(
	ctx context.Context,
	kubeClient kubernetes.Interface,
	mcoClient machineconfigclient.Interface,
	nodeName, originalBootID string,
	originalUnschedulable bool,
	originalConfigName string,
	duration time.Duration,
) error {
	interval := 10 * time.Second
	deadline := time.Now().Add(duration)

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("context cancelled during TNF degraded observation: %w", ctx.Err())
		default:
		}

		if time.Now().After(deadline) {
			return nil // SUCCESS: node safe + MCP blocked
		}

		// NODE SAFETY CHECKS
		node, err := kubeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get node %q during observation: %w", nodeName, err)
		}

		if node.Status.NodeInfo.BootID != originalBootID {
			return fmt.Errorf("node %q reboot detected (BootID changed)", nodeName)
		}

		if node.Spec.Unschedulable && !originalUnschedulable {
			return fmt.Errorf("node %q became unschedulable (drain detected)", nodeName)
		}

		// MCP BLOCKAGE CHECK
		mcp, err := mcoClient.MachineconfigurationV1().
			MachineConfigPools().
			Get(context.Background(), "master", metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get master MCP during observation: %w", err)
		}

		cfg := mcp.Status.Configuration.Name
		if cfg != "" && cfg != originalConfigName {
			return fmt.Errorf("master MCP progressed to configuration %q (expected %q while degraded)", cfg, originalConfigName)
		}
		time.Sleep(interval)
	}
}
