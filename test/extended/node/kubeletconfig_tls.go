package node

import (
	"context"
	"fmt"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	configv1 "github.com/openshift/api/config/v1"
	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	machineconfigclient "github.com/openshift/client-go/machineconfiguration/clientset/versioned"
	exutil "github.com/openshift/origin/test/extended/util"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
)

// This test suite validates that the kubelet TLS configuration can be changed
// via a KubeletConfig resource applied to a custom MachineConfigPool containing
// a single worker node. Using a custom pool avoids rebooting all workers and
// makes the test significantly faster.
//
// The cluster default TLS profile depends on how the cluster was installed
// (the installer defaults to Modern since CNTRLPLANE-4177, older installs and
// clusters with tlsProfileType=Intermediate use TLS 1.2), so the test applies
// whichever profile differs from the node's current default.
var _ = g.Describe("[Suite:openshift/nodes/isolated][sig-node] Kubelet TLS configuration",
	g.Label("NodeResource", "NodeResourceNumNodes=1", "NodeResourceName=kubeletconfig_tls", "NodeResourceMCP"),
	func() {
		var (
			oc                = exutil.NewCLIWithoutNamespace("node-kubeletconfig-tls")
			kubeletConfigName = "tls-kubelet-config"
			testMCPName       = "kubelet-tls-test"
		)

		skipUnsupportedTopologies := func(ctx context.Context) {
			skipOnSingleNodeTopology(oc)
			skipOnTwoNodeTopology(oc)
			SkipOnHyperShift(ctx, oc)
		}

		g.It("should change kubelet TLS min version via KubeletConfig on a custom pool [apigroup:machineconfiguration.openshift.io]", func(ctx context.Context) {
			skipUnsupportedTopologies(ctx)
			EnsureNodeResourceNodesReady(ctx, oc, "kubeletconfig_tls")

			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating machine configuration client")

			g.By("Selecting a worker node for testing")
			testNode, err := GetNodeResource(ctx, oc, "kubeletconfig_tls")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Selected node %s for TLS configuration test", testNode)

			g.By("Checking default TLS configuration")
			nodeCfg, err := getKubeletConfigFromNode(ctx, oc, testNode)
			o.Expect(err).NotTo(o.HaveOccurred(), "Error reading kubelet config from node %s", testNode)
			defaultTLSVersion := nodeCfg.TLSMinVersion
			framework.Logf("Default TLS version: %q", defaultTLSVersion)

			var (
				targetProfile      configv1.TLSProfileType
				expectedTLSVersion string
			)
			switch defaultTLSVersion {
			case "", "VersionTLS12":
				targetProfile = configv1.TLSProfileModernType
				expectedTLSVersion = "VersionTLS13"
			case "VersionTLS13":
				targetProfile = configv1.TLSProfileIntermediateType
				expectedTLSVersion = "VersionTLS12"
			default:
				framework.Failf("Unexpected default TLS version %q, expected VersionTLS12, VersionTLS13, or empty (cluster default)", defaultTLSVersion)
			}

			// Register cleanup BEFORE MCP creation so it always runs
			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: cleanup had errors: %v", err)
				}
			})

			// Create custom MCP for the node
			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, testNode)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By(fmt.Sprintf("Creating KubeletConfig with %s TLS profile (%s) targeting pool %s", targetProfile, expectedTLSVersion, testMCPName))
			kubeletConfig := &mcfgv1.KubeletConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: kubeletConfigName,
				},
				Spec: mcfgv1.KubeletConfigSpec{
					MachineConfigPoolSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"machineconfiguration.openshift.io/pool": testMCPName,
						},
					},
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: targetProfile,
					},
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, testMCPName)
				o.Expect(err).NotTo(o.HaveOccurred(), "Cleanup: failed to delete KubeletConfig %s", kubeletConfigName)
			})

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			g.By(fmt.Sprintf("Verifying node %s is Ready and Done after rollout", testNode))
			updatedNode, err := oc.AdminKubeClient().CoreV1().Nodes().Get(ctx, testNode, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting node %s after rollout", testNode)
			o.Expect(isNodeInReadyState(updatedNode)).To(o.BeTrue(), "Node %s is not in Ready state after rollout", testNode)

			nodeState := updatedNode.Annotations["machineconfiguration.openshift.io/state"]
			o.Expect(nodeState).To(o.Equal("Done"), "Node %s is in state %q, expected 'Done'", testNode, nodeState)

			g.By(fmt.Sprintf("Verifying TLS version changed to %s", expectedTLSVersion))
			nodeCfg, err = getKubeletConfigFromNode(ctx, oc, testNode)
			o.Expect(err).NotTo(o.HaveOccurred(), "Error reading kubelet config from node %s after rollout", testNode)
			actualTLSVersion := nodeCfg.TLSMinVersion

			o.Expect(actualTLSVersion).To(o.Equal(expectedTLSVersion),
				"TLS version should be %q, but got %q", expectedTLSVersion, actualTLSVersion)

			framework.Logf("Successfully verified kubelet TLS change from %s to %s on node %s",
				defaultTLSVersion, actualTLSVersion, testNode)
		})
	})
