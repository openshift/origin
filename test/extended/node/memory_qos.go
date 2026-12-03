package node

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"

	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	machineconfigclient "github.com/openshift/client-go/machineconfiguration/clientset/versioned"
	exutil "github.com/openshift/origin/test/extended/util"
)

const (
	memoryPageSize = 4096 // Memory page size in bytes
)

var _ = g.Describe("[Suite:openshift/nodes/isolated][sig-node][FeatureGate:MemoryQoS] Memory QoS",
	g.Label("NodeResource", "NodeResourceNumNodes=1", "NodeResourceName=memory_qos"),
	g.Ordered, g.Serial, func() {
		oc := exutil.NewCLIWithoutNamespace("memory-qos")
		var selfLabeledNode string // set when we auto-label a node for non-CI runs

		// BeforeAll auto-labels a worker node when running outside CI (no pre-labeled node).
		// In CI the NodeResource scheduler labels the node before the suite starts, so this
		// is a no-op there. The label is removed in AfterAll to leave the cluster clean.
		g.BeforeAll(func(ctx context.Context) {
			nodes, err := GetNodeResourceNodes(ctx, oc, "memory_qos")
			if err != nil || len(nodes) == 0 {
				nodeName := GetFirstReadyWorkerNode(oc)
				o.Expect(nodeName).NotTo(o.BeEmpty(), "Need at least one ready worker node for Memory QoS tests")
				_, patchErr := oc.AdminKubeClient().CoreV1().Nodes().Patch(ctx, nodeName,
					types.MergePatchType,
					[]byte(fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, NodeResourceLabelKey, "memory_qos")),
					metav1.PatchOptions{})
				o.Expect(patchErr).NotTo(o.HaveOccurred(), "Should label node %s for Memory QoS tests", nodeName)
				selfLabeledNode = nodeName
				framework.Logf("Auto-labeled node %s with %s=memory_qos for this test run", nodeName, NodeResourceLabelKey)
			}
		})

		g.AfterAll(func(ctx context.Context) {
			if selfLabeledNode == "" {
				return
			}
			_, err := oc.AdminKubeClient().CoreV1().Nodes().Patch(ctx, selfLabeledNode,
				types.MergePatchType,
				[]byte(fmt.Sprintf(`{"metadata":{"labels":{%q:null}}}`, NodeResourceLabelKey)),
				metav1.PatchOptions{})
			if err != nil {
				framework.Logf("Warning: failed to remove NodeResource label from %s: %v", selfLabeledNode, err)
			} else {
				framework.Logf("Removed auto-added NodeResource label from %s", selfLabeledNode)
			}
		})

		g.BeforeEach(func(ctx context.Context) {
			SkipOnMicroShift(oc)
			SkipOnHyperShift(ctx, oc)
			EnsureNodeResourceNodesReady(ctx, oc, "memory_qos")
		})

		g.It("should set memory.min protection equal to memory request for Guaranteed pods [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-guaranteed-test"
			kubeletConfigName := "memory-qos-guaranteed-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			// Check if cgroups v2 is available
			SkipIfCgroupsV1(ctx, oc, nodeName)

			// Register cleanup
			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			// Create custom MCP for the node
			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			// Apply KubeletConfig with Memory QoS enabled
			g.By("Creating KubeletConfig with Memory QoS enabled")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			// Verify feature is enabled
			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Create Guaranteed pod
			g.By("Creating Guaranteed pod with requests.memory=256Mi, limits.memory=256Mi")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "guaranteed-pod-test"
			memoryRequest := resource.MustParse("256Mi")
			// Guaranteed QoS requires cpu request == cpu limit for every container.
			cpuRequest := resource.MustParse("100m")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
									corev1.ResourceCPU:    cpuRequest,
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
									corev1.ResourceCPU:    cpuRequest,
								},
							},
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			o.Expect(pod.Status.QOSClass).To(o.Equal(corev1.PodQOSGuaranteed), "Pod should have QoSClass=Guaranteed")

			// Verify cgroup values
			g.By("Verifying pod and container cgroup memory.min values")
			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			// Check pod cgroup memory.min
			podMemoryMin, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.min")
			expectedMemoryMin := memoryRequest.Value()
			o.Expect(podMemoryMin).To(o.BeNumerically("==", expectedMemoryMin),
				fmt.Sprintf("Pod cgroup memory.min should be %d (256Mi)", expectedMemoryMin))

			// Check container cgroup memory.min
			containerMemoryMin, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container cgroup memory.min")
			o.Expect(containerMemoryMin).To(o.BeNumerically("==", expectedMemoryMin),
				fmt.Sprintf("Container cgroup memory.min should be %d (256Mi)", expectedMemoryMin))

			// Check memory.low is 0 or not set
			podMemoryLow, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.low")
			o.Expect(podMemoryLow).To(o.BeNumerically("==", 0), "Pod cgroup memory.low should be 0")

			// Check memory.high is "max" (Guaranteed pods not throttled)
			podMemoryHigh, err := readPodCgroupMemoryString(ctx, oc, nodeName, podUID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.high")
			o.Expect(podMemoryHigh).To(o.Equal("max"), "Guaranteed pod memory.high should be 'max'")

			framework.Logf("Successfully verified TC-01: Guaranteed pod memory protection")
		})

		g.It("should set memory.low protection equal to memory request for Burstable pods [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-burstable-test"
			kubeletConfigName := "memory-qos-burstable-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with Memory QoS enabled")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Create Burstable pod
			g.By("Creating Burstable pod with requests.memory=128Mi, limits.memory=512Mi")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "burstable-pod-test"
			memoryRequest := resource.MustParse("128Mi")
			memoryLimit := resource.MustParse("512Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: memoryLimit,
								},
							},
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			o.Expect(pod.Status.QOSClass).To(o.Equal(corev1.PodQOSBurstable), "Pod should have QoSClass=Burstable")

			// Verify cgroup values
			g.By("Verifying pod and container cgroup memory.low values")
			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			// Check pod cgroup memory.low
			podMemoryLow, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.low")
			expectedMemoryLow := memoryRequest.Value()
			o.Expect(podMemoryLow).To(o.BeNumerically("==", expectedMemoryLow),
				fmt.Sprintf("Pod cgroup memory.low should be %d (128Mi)", expectedMemoryLow))

			// Check container cgroup memory.low
			containerMemoryLow, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container cgroup memory.low")
			o.Expect(containerMemoryLow).To(o.BeNumerically("==", expectedMemoryLow),
				fmt.Sprintf("Container cgroup memory.low should be %d (128Mi)", expectedMemoryLow))

			// Check memory.min is 0
			podMemoryMin, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.min")
			o.Expect(podMemoryMin).To(o.BeNumerically("==", 0), "Pod cgroup memory.min should be 0")

			framework.Logf("Successfully verified TC-02: Burstable pod memory protection")
		})

		g.It("should not set memory protection for BestEffort pods [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-besteffort-test"
			kubeletConfigName := "memory-qos-besteffort-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with Memory QoS enabled")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Create BestEffort pod
			g.By("Creating BestEffort pod with no requests/limits")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "besteffort-pod-test"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			o.Expect(pod.Status.QOSClass).To(o.Equal(corev1.PodQOSBestEffort), "Pod should have QoSClass=BestEffort")

			// Verify cgroup values
			g.By("Verifying BestEffort pod has no memory protection")
			podUID := string(pod.UID)

			podMemoryMin, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.min")
			o.Expect(podMemoryMin).To(o.BeNumerically("==", 0), "BestEffort pod memory.min should be 0")

			podMemoryLow, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.low")
			o.Expect(podMemoryLow).To(o.BeNumerically("==", 0), "BestEffort pod memory.low should be 0")

			framework.Logf("Successfully verified TC-03: BestEffort pod has no protection")
		})

		g.It("should calculate memory.high correctly for Burstable pods [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-throttling-test"
			kubeletConfigName := "memory-qos-throttling-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with Memory QoS and throttlingFactor=0.9")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Create Burstable pod
			g.By("Creating Burstable pod with requests=128Mi, limits=512Mi")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "throttling-test-pod"
			memoryRequest := resource.MustParse("128Mi")
			memoryLimit := resource.MustParse("512Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: memoryLimit,
								},
							},
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)

			// Pod-level memory.high is always "max"; throttling is applied at container level (UP-09).
			// Formula: floor[(request + throttlingFactor * (limit - request)) / pageSize] * pageSize
			g.By("Verifying container cgroup memory.high")
			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			expectedMemoryHigh := calculateExpectedMemoryHigh(memoryRequest.Value(), memoryLimit.Value(), 0.9)
			framework.Logf("Expected memory.high: %d", expectedMemoryHigh)

			podMemoryHighStr, err := readPodCgroupMemoryString(ctx, oc, nodeName, podUID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.high")
			o.Expect(podMemoryHighStr).To(o.Equal("max"), "Pod-level memory.high should be 'max' — throttling applies at container level")

			containerMemoryHigh, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container cgroup memory.high")
			o.Expect(containerMemoryHigh).NotTo(o.BeZero(), "Container memory.high should not be 'max' for Burstable pod")

			// Allow tolerance of 1 page (4096 bytes)
			o.Expect(containerMemoryHigh).To(o.BeNumerically("~", expectedMemoryHigh, memoryPageSize),
				fmt.Sprintf("Container memory.high should be approximately %d (within 1 page)", expectedMemoryHigh))

			framework.Logf("Successfully verified TC-04: Burstable pod container memory.high calculation")
		})

		g.It("should calculate memory.high based on node allocatable for BestEffort pods [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-besteffort-throttle-test"
			kubeletConfigName := "memory-qos-besteffort-throttle-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with Memory QoS and throttlingFactor=0.9")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Get node allocatable memory
			g.By("Getting node allocatable memory")
			node, err := oc.AdminKubeClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "Should get node")
			nodeAllocatable := node.Status.Allocatable.Memory().Value()
			framework.Logf("Node allocatable memory: %d bytes", nodeAllocatable)

			// Create BestEffort pod
			g.By("Creating BestEffort pod")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "besteffort-throttle-test"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)

			// Pod-level memory.high is always "max"; throttling is applied at container level (UP-09).
			// Kubelet uses nodeAllocatable + evictionHard internally (not just the API allocatable value).
			g.By("Verifying BestEffort pod memory.high at container level")
			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			podMemoryHighStr, err := readPodCgroupMemoryString(ctx, oc, nodeName, podUID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.high")
			o.Expect(podMemoryHighStr).To(o.Equal("max"), "Pod-level memory.high should be 'max' — throttling applies at container level")

			containerMemoryHigh, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container cgroup memory.high")
			o.Expect(containerMemoryHigh).NotTo(o.BeZero(), "Container memory.high should be set for BestEffort pod (throttling applied)")

			framework.Logf("Container memory.high=%d (node allocatable=%d)", containerMemoryHigh, nodeAllocatable)
			framework.Logf("Successfully verified TC-05: BestEffort pod container memory.high is set")
		})

		g.It("should not throttle Guaranteed pods [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-guaranteed-throttle-test"
			kubeletConfigName := "memory-qos-guaranteed-throttle-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with Memory QoS and throttlingFactor=0.9")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Create Guaranteed pod
			g.By("Creating Guaranteed pod")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "guaranteed-no-throttle-test"
			memoryRequest := resource.MustParse("256Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
							},
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)

			// Verify memory.high is "max"
			g.By("Verifying Guaranteed pod memory.high is 'max'")
			podUID := string(pod.UID)

			podMemoryHigh, err := readPodCgroupMemoryString(ctx, oc, nodeName, podUID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.high")
			o.Expect(podMemoryHigh).To(o.Equal("max"), "Guaranteed pod memory.high should be 'max' (no throttling)")

			framework.Logf("Successfully verified TC-06: Guaranteed pod has no throttling")
		})

		g.It("should reject user-supplied featureGates in KubeletConfig [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			kubeletConfigName := "memory-qos-featuregate-reject-test"

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			// MCO must reject any KubeletConfig that sets featureGates — the MemoryQoS gate
			// is platform-managed and cannot be overridden by users.
			g.By("Creating KubeletConfig with featureGates.MemoryQoS=false")
			kubeletConfig := &mcfgv1.KubeletConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: kubeletConfigName,
				},
				Spec: mcfgv1.KubeletConfigSpec{
					KubeletConfig: &runtime.RawExtension{
						Raw: []byte(`{"featureGates":{"MemoryQoS":false},"memoryReservationPolicy":"None"}`),
					},
					MachineConfigPoolSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"machineconfiguration.openshift.io/pool": "worker",
						},
					},
				},
			}

			_, err = mcClient.MachineconfigurationV1().KubeletConfigs().Create(ctx, kubeletConfig, metav1.CreateOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "Should be able to create KubeletConfig resource")

			g.By("Verifying MCO rejects the KubeletConfig with a Failure status condition")
			o.Eventually(func() bool {
				kc, err := mcClient.MachineconfigurationV1().KubeletConfigs().Get(ctx, kubeletConfigName, metav1.GetOptions{})
				if err != nil {
					framework.Logf("Error getting KubeletConfig: %v", err)
					return false
				}
				for _, condition := range kc.Status.Conditions {
					if condition.Type == mcfgv1.KubeletConfigFailure && condition.Status == corev1.ConditionTrue {
						framework.Logf("KubeletConfig correctly rejected: %s", condition.Message)
						return true
					}
				}
				framework.Logf("KubeletConfig not yet rejected; conditions: %v", kc.Status.Conditions)
				return false
			}, 2*time.Minute, 5*time.Second).Should(o.BeTrue(),
				"MCO should reject KubeletConfig containing featureGates with a Failure condition")

			framework.Logf("Successfully verified TC-07: MCO rejects user-supplied featureGates")
		})

		g.It("should disable throttling when throttlingFactor is nil [Traceability:OCPSTRAT-2977,k/k#139530]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-no-throttle-test"
			kubeletConfigName := "memory-qos-no-throttle-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			// Apply config with throttlingFactor=nil
			g.By("Creating KubeletConfig with throttlingFactor=nil")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", nil)

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Create Burstable pod
			g.By("Creating Burstable pod")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "no-throttle-test-pod"
			memoryRequest := resource.MustParse("128Mi")
			memoryLimit := resource.MustParse("512Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: memoryLimit,
								},
							},
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)

			// Verify memory.high is "max" (no throttling)
			g.By("Verifying memory.high is 'max'")
			podMemoryHigh, err := readPodCgroupMemoryString(ctx, oc, nodeName, podUID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.high")
			o.Expect(podMemoryHigh).To(o.Equal("max"), "Pod memory.high should be 'max' when throttlingFactor=nil")

			// Verify memory.low is still set (protection independent)
			g.By("Verifying memory.low is still set")
			podMemoryLow, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.low")
			expectedMemoryLow := memoryRequest.Value()
			o.Expect(podMemoryLow).To(o.BeNumerically("==", expectedMemoryLow),
				fmt.Sprintf("Pod memory.low should still be %d (128Mi)", expectedMemoryLow))

			framework.Logf("Successfully verified TC-08: throttlingFactor=nil disables throttling")
		})

		g.It("should disable protection when reservationPolicy is None [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-no-protection-test"
			kubeletConfigName := "memory-qos-no-protection-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			// Apply config with reservationPolicy=None
			g.By("Creating KubeletConfig with reservationPolicy=None")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "None", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Create Guaranteed pod
			g.By("Creating Guaranteed pod")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "no-protection-test-pod"
			memoryRequest := resource.MustParse("256Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
							},
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)

			// Verify memory.min and memory.low are 0
			g.By("Verifying memory.min and memory.low are 0")
			podMemoryMin, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.min")
			o.Expect(podMemoryMin).To(o.BeNumerically("==", 0), "Pod memory.min should be 0 when reservationPolicy=None")

			podMemoryLow, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.low")
			o.Expect(podMemoryLow).To(o.BeNumerically("==", 0), "Pod memory.low should be 0 when reservationPolicy=None")

			framework.Logf("Successfully verified TC-11: reservationPolicy=None disables protection")
		})

		g.It("should clear stale cgroup values when policy changes [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-policy-change-test"
			kubeletConfigName := "memory-qos-policy-change-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			// Step 1: Enable with TieredReservation
			g.By("Step 1: Enabling Memory QoS with TieredReservation")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Create Burstable pod to confirm memory.low is set before the policy change
			g.By("Step 2: Creating Burstable pod")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "policy-change-test-pod"
			memoryRequest := resource.MustParse("128Mi")
			memoryLimit := resource.MustParse("512Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: memoryLimit,
								},
							},
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)

			// Verify memory.low is set on the pod and on the Burstable QoS slice
			g.By("Step 3: Verifying Burstable pod memory.low and QoS slice are set with TieredReservation")
			podMemoryLow, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.low")
			o.Expect(podMemoryLow).To(o.BeNumerically(">", 0), "Pod memory.low should be set")

			burstableSliceMemLow, err := parseCgroupInt64(ctx, oc, nodeName,
				"/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read Burstable QoS slice memory.low")
			o.Expect(burstableSliceMemLow).To(o.BeNumerically(">", 0),
				"Burstable QoS slice memory.low should be set with TieredReservation")

			// Delete the pod before the rollout so the node drain is not blocked
			g.By("Step 4: Changing reservationPolicy to None (triggers node drain and reboot via MCP rollout)")
			err = oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(ctx, podName, metav1.DeleteOptions{})
			if err != nil {
				framework.Logf("Warning: failed to delete pod before rollout: %v", err)
			}

			kubeletConfig = createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "None", ptr.To(0.9))
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should update KubeletConfig and complete MCP rollout")

			// After the MCP rollout the node has drained and rebooted; the original pod and its
			// cgroup slice no longer exist. Verify protection is cleared at the kubepods root and
			// Burstable QoS slice, then confirm a freshly scheduled pod also gets no protection.
			g.By("Step 5: Verifying kubepods root cgroup protection values are 0")
			kpMemoryMin, err := parseCgroupInt64(ctx, oc, nodeName, "/sys/fs/cgroup/kubepods.slice/memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read kubepods.slice memory.min")
			o.Expect(kpMemoryMin).To(o.BeNumerically("==", 0), "kubepods.slice memory.min should be 0")

			kpMemoryLow, err := parseCgroupInt64(ctx, oc, nodeName, "/sys/fs/cgroup/kubepods.slice/memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read kubepods.slice memory.low")
			o.Expect(kpMemoryLow).To(o.BeNumerically("==", 0), "kubepods.slice memory.low should be 0")

			burstableSliceMemLowAfter, err := parseCgroupInt64(ctx, oc, nodeName,
				"/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read Burstable QoS slice memory.low after policy change")
			o.Expect(burstableSliceMemLowAfter).To(o.BeNumerically("==", 0),
				"Burstable QoS slice memory.low should be 0 after policy change to None")

			g.By("Step 6: Creating new Burstable pod and verifying no protection is set")
			newPodName := "policy-change-new-pod"
			newPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      newPodName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: memoryLimit,
								},
							},
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", newPodName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, newPodName, metav1.DeleteOptions{})
			})

			newPod = CreatePodAndWaitForRunning(ctx, oc, newPod)
			newPodUID := string(newPod.UID)

			newPodMemoryMin, err := readPodCgroupMemoryValue(ctx, oc, nodeName, newPodUID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read new pod cgroup memory.min")
			o.Expect(newPodMemoryMin).To(o.BeNumerically("==", 0), "New pod memory.min should be 0 with reservationPolicy=None")

			newPodMemoryLow, err := readPodCgroupMemoryValue(ctx, oc, nodeName, newPodUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read new pod cgroup memory.low")
			o.Expect(newPodMemoryLow).To(o.BeNumerically("==", 0), "New pod memory.low should be 0 with reservationPolicy=None")

			framework.Logf("Successfully verified TC-12: Policy change clears stale cgroup values")
		})

		g.It("should apply throttling to pods without memory limit [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-no-limit-test"
			kubeletConfigName := "memory-qos-no-limit-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with Memory QoS and throttlingFactor=0.9")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Get node allocatable memory
			g.By("Getting node allocatable memory")
			node, err := oc.AdminKubeClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "Should get node")
			nodeAllocatable := node.Status.Allocatable.Memory().Value()
			framework.Logf("Node allocatable memory: %d bytes", nodeAllocatable)

			// Create pod with request but no limit
			g.By("Creating pod with memory request but no limit")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "no-limit-test-pod"
			memoryRequest := resource.MustParse("128Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: namespace,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: memoryRequest,
								},
							},
						},
					},
					NodeName: nodeName,
				},
			}

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)

			// Verify memory.low is set
			g.By("Verifying memory.low is set")
			podMemoryLow, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.low")
			expectedMemoryLow := memoryRequest.Value()
			o.Expect(podMemoryLow).To(o.BeNumerically("==", expectedMemoryLow),
				fmt.Sprintf("Pod memory.low should be %d (128Mi)", expectedMemoryLow))

			// Pod-level memory.high is always "max"; throttling is applied at container level (UP-09).
			// Kubelet uses nodeAllocatable + evictionHard as the effective limit for unlimited containers.
			g.By("Verifying memory.high is applied at container level")
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			podMemoryHighStr, err := readPodCgroupMemoryString(ctx, oc, nodeName, podUID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.high")
			o.Expect(podMemoryHighStr).To(o.Equal("max"), "Pod-level memory.high should be 'max' — throttling applies at container level")

			containerMemoryHigh, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container cgroup memory.high")
			o.Expect(containerMemoryHigh).NotTo(o.BeZero(), "Container memory.high should be set when no limit is specified (uses node allocatable as effective limit)")

			framework.Logf("Container memory.high=%d (node allocatable=%d)", containerMemoryHigh, nodeAllocatable)
			framework.Logf("Successfully verified TC-15: Pod without limit gets container-level throttling")
		})

		g.It("should not set memory protection or throttling without KubeletConfig [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			// Skip if Memory QoS is already active on this node — TC-16 verifies the default no-op state.
			g.By("Verifying no Memory QoS KubeletConfig is active on the node")
			config, err := getKubeletConfigFromNode(ctx, oc, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read kubelet config from node")
			if string(config.MemoryReservationPolicy) == "TieredReservation" {
				g.Skip("Memory QoS TieredReservation is already active on this node — TC-16 requires the default no-op state")
			}

			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}

			g.By("Creating Guaranteed pod (128Mi request=limit)")
			guaranteedPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "tc16-guaranteed", Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
						},
					}},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, "tc16-guaranteed", metav1.DeleteOptions{})
			})
			guaranteedPod = CreatePodAndWaitForRunning(ctx, oc, guaranteedPod)
			guaranteedUID := string(guaranteedPod.UID)
			guaranteedContainerID := ExtractContainerID(guaranteedPod.Status.ContainerStatuses[0].ContainerID)

			g.By("Creating Burstable pod (128Mi request, 512Mi limit)")
			burstablePod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "tc16-burstable", Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
						},
					}},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, "tc16-burstable", metav1.DeleteOptions{})
			})
			burstablePod = CreatePodAndWaitForRunning(ctx, oc, burstablePod)
			burstableUID := string(burstablePod.UID)
			burstableContainerID := ExtractContainerID(burstablePod.Status.ContainerStatuses[0].ContainerID)

			g.By("Creating BestEffort pod (no requests or limits)")
			bestEffortPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "tc16-besteffort", Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
					}},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, "tc16-besteffort", metav1.DeleteOptions{})
			})
			bestEffortPod = CreatePodAndWaitForRunning(ctx, oc, bestEffortPod)
			bestEffortUID := string(bestEffortPod.UID)
			bestEffortContainerID := ExtractContainerID(bestEffortPod.Status.ContainerStatuses[0].ContainerID)

			g.By("Verifying Guaranteed pod: memory.min=0, memory.high=max (no protection without KubeletConfig)")
			guaranteedMemMin, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, guaranteedUID, guaranteedContainerID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read Guaranteed container memory.min")
			o.Expect(guaranteedMemMin).To(o.BeNumerically("==", 0), "Guaranteed container memory.min should be 0 without KubeletConfig")
			guaranteedMemHigh, err := ReadContainerCgroupValue(ctx, oc, nodeName, guaranteedUID, guaranteedContainerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read Guaranteed container memory.high")
			o.Expect(guaranteedMemHigh).To(o.Equal("max"), "Guaranteed container memory.high should be 'max' without KubeletConfig")

			g.By("Verifying Burstable pod: memory.low=0, memory.high=max (no protection without KubeletConfig)")
			burstableMemLow, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, burstableUID, burstableContainerID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read Burstable container memory.low")
			o.Expect(burstableMemLow).To(o.BeNumerically("==", 0), "Burstable container memory.low should be 0 without KubeletConfig")
			burstableMemHigh, err := ReadContainerCgroupValue(ctx, oc, nodeName, burstableUID, burstableContainerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read Burstable container memory.high")
			o.Expect(burstableMemHigh).To(o.Equal("max"), "Burstable container memory.high should be 'max' without KubeletConfig")

			g.By("Verifying BestEffort pod: memory.high=max (no throttling without KubeletConfig)")
			bestEffortMemHigh, err := ReadContainerCgroupValue(ctx, oc, nodeName, bestEffortUID, bestEffortContainerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read BestEffort container memory.high")
			o.Expect(bestEffortMemHigh).To(o.Equal("max"), "BestEffort container memory.high should be 'max' without KubeletConfig")

			framework.Logf("Successfully verified TC-16: No protection or throttling without KubeletConfig")
		})

		g.It("should throttle container exceeding memory.high without OOM kill [Traceability:OCPSTRAT-2977]", g.Label("Slow"), func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-throttle-behavior-test"
			kubeletConfigName := "memory-qos-throttle-behavior-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with Memory QoS and throttlingFactor=0.9")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Burstable pod: requests=64Mi, limits=256Mi
			// memory.high = floor(64Mi + 0.9*(256Mi-64Mi) / pageSize) * pageSize ≈ 237Mi
			memoryRequest := resource.MustParse("64Mi")
			memoryLimit := resource.MustParse("256Mi")
			expectedMemoryHigh := calculateExpectedMemoryHigh(memoryRequest.Value(), memoryLimit.Value(), 0.9)
			framework.Logf("Expected memory.high: %d bytes", expectedMemoryHigh)

			// Allocate 240Mi via dd to /dev/shm (tmpfs, counted in cgroup).
			// /dev/shm defaults to 64Mi in pods; override it with a memory-backed emptyDir so the write succeeds.
			// Combined with process overhead the total RSS exceeds memory.high, triggering throttling not OOM kill.
			g.By("Creating Burstable pod that allocates 240Mi to /dev/shm to exceed memory.high")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "throttle-behavior-test-pod"
			dshmSizeLimit := resource.MustParse("512Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "test-container",
						Image:   "image-registry.openshift-image-registry.svc:5000/openshift/tools:latest",
						Command: []string{"/bin/sh", "-c", "dd if=/dev/zero of=/dev/shm/m bs=1M count=240 && sleep 3600"},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: memoryRequest},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: memoryLimit},
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "dshm",
							MountPath: "/dev/shm",
						}},
					}},
					NodeName: nodeName,
					Volumes: []corev1.Volume{{
						Name: "dshm",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{
								Medium:    corev1.StorageMediumMemory,
								SizeLimit: &dshmSizeLimit,
							},
						},
					}},
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			g.By("Verifying container memory.high is set to the calculated throttle value")
			containerMemoryHigh, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.high")
			o.Expect(containerMemoryHigh).To(o.BeNumerically("~", expectedMemoryHigh, memoryPageSize),
				fmt.Sprintf("Container memory.high should be approximately %d (within 1 page)", expectedMemoryHigh))

			g.By("Waiting for memory.events high counter to increment (throttling observed, not OOM)")
			o.Eventually(func() (int64, error) {
				events, err := readContainerMemoryEvents(ctx, oc, nodeName, podUID, containerID)
				if err != nil {
					return 0, err
				}
				framework.Logf("memory.events: high=%d oom_kill=%d", events["high"], events["oom_kill"])
				return events["high"], nil
			}, 2*time.Minute, 5*time.Second).Should(o.BeNumerically(">", 0),
				"memory.events high counter should be non-zero — container is throttled not OOM killed")

			g.By("Verifying pod remains Running after throttling (not OOM killed)")
			currentPod, err := oc.AdminKubeClient().CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "Should get pod status")
			o.Expect(currentPod.Status.Phase).To(o.Equal(corev1.PodRunning), "Pod should remain Running after throttling")

			finalEvents, err := readContainerMemoryEvents(ctx, oc, nodeName, podUID, containerID)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read final memory.events")
			o.Expect(finalEvents["oom_kill"]).To(o.BeNumerically("==", 0), "oom_kill should be 0 — container was throttled not OOM killed")

			framework.Logf("Successfully verified TC-17: Container throttled (high=%d) without OOM kill", finalEvents["high"])
		})

		g.It("should sum container memory requests for multi-container pod protection [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-multicontainer-test"
			kubeletConfigName := "memory-qos-multicontainer-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})

			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with Memory QoS and TieredReservation")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))

			g.By("Applying KubeletConfig and waiting for MCP rollout")
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Two containers, each requests=64Mi, limits=256Mi.
			// Pod-level memory.low = sum of container requests = 128Mi = 134217728 bytes.
			containerRequest := resource.MustParse("64Mi")
			containerLimit := resource.MustParse("256Mi")
			expectedPodMemoryLow := 2 * containerRequest.Value()

			g.By("Creating Burstable pod with two containers, each requesting 64Mi")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "multicontainer-protection-test"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "container-one",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceMemory: containerRequest},
								Limits:   corev1.ResourceList{corev1.ResourceMemory: containerLimit},
							},
						},
						{
							Name:  "container-two",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceMemory: containerRequest},
								Limits:   corev1.ResourceList{corev1.ResourceMemory: containerLimit},
							},
						},
					},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				framework.Logf("Cleaning up pod %s", podName)
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})

			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)

			o.Expect(pod.Status.ContainerStatuses).To(o.HaveLen(2), "Pod should have 2 container statuses")
			containerOneID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)
			containerTwoID := ExtractContainerID(pod.Status.ContainerStatuses[1].ContainerID)

			g.By("Verifying pod-level memory.low equals sum of container requests (128Mi)")
			podMemoryLow, err := readPodCgroupMemoryValue(ctx, oc, nodeName, podUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod cgroup memory.low")
			o.Expect(podMemoryLow).To(o.BeNumerically("==", expectedPodMemoryLow),
				fmt.Sprintf("Pod memory.low should be %d (sum of 2×64Mi container requests)", expectedPodMemoryLow))

			g.By("Verifying each container memory.low equals its individual request (64Mi)")
			containerOneMemLow, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerOneID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container-one cgroup memory.low")
			o.Expect(containerOneMemLow).To(o.BeNumerically("==", containerRequest.Value()),
				fmt.Sprintf("container-one memory.low should be %d (64Mi request)", containerRequest.Value()))

			containerTwoMemLow, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerTwoID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container-two cgroup memory.low")
			o.Expect(containerTwoMemLow).To(o.BeNumerically("==", containerRequest.Value()),
				fmt.Sprintf("container-two memory.low should be %d (64Mi request)", containerRequest.Value()))

			framework.Logf("Successfully verified TC-18: pod.memory.low=%d = container-one(%d) + container-two(%d)",
				podMemoryLow, containerOneMemLow, containerTwoMemLow)
		})

		g.It("should propagate memory protection through QoS cgroup hierarchy [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-hierarchy-test"
			kubeletConfigName := "memory-qos-hierarchy-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with TieredReservation")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// UP-05: hierarchy propagation — Burstable pod requests flow up through kubepods cgroup hierarchy
			// UP-26: kubepods root memory.min must include burstable pod requests
			g.By("Creating Burstable pod (200Mi request, 400Mi limit)")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "hierarchy-test-pod"
			podRequest := resource.MustParse("200Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: podRequest},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("400Mi")},
						},
					}},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})
			CreatePodAndWaitForRunning(ctx, oc, pod)

			g.By("Verifying kubepods.slice/memory.min > 0 (UP-26: includes burstable requests)")
			kubepodsMemMin, err := parseCgroupInt64(ctx, oc, nodeName, "/sys/fs/cgroup/kubepods.slice/memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read kubepods.slice memory.min")
			o.Expect(kubepodsMemMin).To(o.BeNumerically(">=", podRequest.Value()),
				"kubepods.slice memory.min must include the burstable pod's request for hierarchy protection")

			g.By("Verifying kubepods.slice/memory.low > 0 (UP-05: Burstable protection propagates to root)")
			kubepodsMemLow, err := parseCgroupInt64(ctx, oc, nodeName, "/sys/fs/cgroup/kubepods.slice/memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read kubepods.slice memory.low")
			o.Expect(kubepodsMemLow).To(o.BeNumerically(">", 0),
				"kubepods.slice memory.low must be > 0 for burstable effective_low to propagate")

			g.By("Verifying kubepods-burstable.slice/memory.low > 0 (UP-05: Burstable QoS slice has protection)")
			burstableMemLow, err := parseCgroupInt64(ctx, oc, nodeName, "/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read kubepods-burstable.slice memory.low")
			o.Expect(burstableMemLow).To(o.BeNumerically(">", 0),
				"kubepods-burstable.slice memory.low must be > 0 when a Burstable pod is running with TieredReservation")

			framework.Logf("Successfully verified UP-05+UP-26: kubepods.min=%d kubepods.low=%d burstable.low=%d",
				kubepodsMemMin, kubepodsMemLow, burstableMemLow)
		})

		g.It("should remove memory protection contribution when Burstable pod is deleted [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-deletion-test"
			kubeletConfigName := "memory-qos-deletion-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with TieredReservation")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			g.By("Reading burstable QoS slice memory.low before pod creation")
			burstableSlicePath := "/sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/memory.low"
			beforeLow, err := parseCgroupInt64(ctx, oc, nodeName, burstableSlicePath)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read burstable slice memory.low before pod creation")
			framework.Logf("burstable.slice memory.low before pod creation: %d", beforeLow)

			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "deletion-test-pod"
			podRequest := resource.MustParse("200Mi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: podRequest},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("400Mi")},
						},
					}},
					NodeName: nodeName,
				},
			}

			g.By("Creating Burstable pod (200Mi request) and verifying burstable.slice memory.low increases")
			CreatePodAndWaitForRunning(ctx, oc, pod)
			o.Eventually(func() (int64, error) {
				return parseCgroupInt64(ctx, oc, nodeName, burstableSlicePath)
			}, 2*time.Minute, 5*time.Second).Should(o.BeNumerically(">=", beforeLow+podRequest.Value()),
				"burstable.slice memory.low should increase after pod creation")

			g.By("Deleting pod and verifying burstable.slice memory.low decreases back")
			err = oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(ctx, podName, metav1.DeleteOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "Should delete pod")
			o.Eventually(func() (int64, error) {
				return parseCgroupInt64(ctx, oc, nodeName, burstableSlicePath)
			}, 2*time.Minute, 5*time.Second).Should(o.BeNumerically("<=", beforeLow),
				"burstable.slice memory.low should decrease after pod deletion")

			framework.Logf("Successfully verified UP-27: burstable.slice memory.low cleaned up after pod deletion")
		})

		g.It("should set memory.low for Burstable pod when memory request equals limit but CPU differs [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-cpu-mismatch-test"
			kubeletConfigName := "memory-qos-cpu-mismatch-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with TieredReservation")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// Pod is Burstable because CPU request != CPU limit (memory request == memory limit).
			// TieredReservation should still apply memory.low = memory request.
			memSize := resource.MustParse("128Mi")
			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "cpu-mismatch-burstable-test"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceMemory: memSize,
								corev1.ResourceCPU:    resource.MustParse("100m"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceMemory: memSize,
								corev1.ResourceCPU:    resource.MustParse("200m"),
							},
						},
					}},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})
			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			o.Expect(pod.Status.QOSClass).To(o.Equal(corev1.PodQOSBurstable), "Pod should be Burstable due to CPU mismatch")

			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			g.By("Verifying container memory.low = memory request (pod is Burstable due to CPU mismatch)")
			containerMemLow, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.low")
			o.Expect(containerMemLow).To(o.BeNumerically("==", memSize.Value()),
				fmt.Sprintf("Burstable container memory.low should equal memory request %d (128Mi)", memSize.Value()))

			g.By("Verifying container memory.min = 0 (pod is Burstable, not Guaranteed)")
			containerMemMin, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.min")
			o.Expect(containerMemMin).To(o.BeNumerically("==", 0),
				"Burstable container memory.min should be 0 (memory.min is for Guaranteed only)")

			framework.Logf("Successfully verified UP-25: CPU-mismatch Burstable pod gets memory.low=%d, memory.min=0", containerMemLow)
		})

		g.It("should set memory.high equal to memory limit when throttlingFactor is 1.0 [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-factor1-test"
			kubeletConfigName := "memory-qos-factor1-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with throttlingFactor=1.0")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(1.0))
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			// With factor=1.0: memory.high = floor[(req + 1.0*(limit-req))/pageSize]*pageSize = limit (page-aligned)
			memoryRequest := resource.MustParse("256Mi")
			memoryLimit := resource.MustParse("512Mi")
			expectedMemoryHigh := calculateExpectedMemoryHigh(memoryRequest.Value(), memoryLimit.Value(), 1.0)
			framework.Logf("Expected memory.high with factor=1.0: %d (should equal limit %d)", expectedMemoryHigh, memoryLimit.Value())

			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "factor1-test-pod"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: memoryRequest},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: memoryLimit},
						},
					}},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})
			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			g.By("Verifying container memory.high equals memory limit (factor=1.0 boundary)")
			containerMemoryHigh, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.high")
			o.Expect(containerMemoryHigh).To(o.BeNumerically("~", expectedMemoryHigh, memoryPageSize),
				fmt.Sprintf("Container memory.high should equal limit %d when throttlingFactor=1.0", expectedMemoryHigh))

			framework.Logf("Successfully verified UP-10: memory.high=%d (limit=%d, factor=1.0)", containerMemoryHigh, memoryLimit.Value())
		})

		g.It("should correctly compute memory.high for multiple request/limit ratios [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-formula-ratios-test"
			kubeletConfigName := "memory-qos-formula-ratios-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			g.By("Creating KubeletConfig with throttlingFactor=0.9")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			verifyMemoryQoSEnabled(ctx, oc, nodeName)

			type ratioCase struct {
				name    string
				request string
				limit   string
			}
			cases := []ratioCase{
				{"low-request", "64Mi", "512Mi"},
				{"half-request", "256Mi", "512Mi"},
				{"high-request", "480Mi", "512Mi"},
			}

			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}

			for _, tc := range cases {
				g.By(fmt.Sprintf("Testing ratio %s: request=%s limit=%s", tc.name, tc.request, tc.limit))
				reqMem := resource.MustParse(tc.request)
				limMem := resource.MustParse(tc.limit)
				expected := calculateExpectedMemoryHigh(reqMem.Value(), limMem.Value(), 0.9)
				framework.Logf("[%s] expected memory.high=%d", tc.name, expected)

				podName := fmt.Sprintf("formula-ratio-%s", tc.name)
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "test-container",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceMemory: reqMem},
								Limits:   corev1.ResourceList{corev1.ResourceMemory: limMem},
							},
						}},
						NodeName: nodeName,
					},
				}
				pod = CreatePodAndWaitForRunning(ctx, oc, pod)
				podUID := string(pod.UID)
				containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

				containerMemoryHigh, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.high")
				o.Expect(err).NotTo(o.HaveOccurred(), fmt.Sprintf("[%s] Should read container memory.high", tc.name))
				o.Expect(containerMemoryHigh).To(o.BeNumerically("~", expected, memoryPageSize),
					fmt.Sprintf("[%s] container memory.high should be ~%d (within 1 page)", tc.name, expected))

				framework.Logf("[%s] PASS: memory.high=%d expected=%d", tc.name, containerMemoryHigh, expected)
				err = oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(ctx, podName, metav1.DeleteOptions{})
				o.Expect(err).NotTo(o.HaveOccurred(), fmt.Sprintf("Should delete pod %s", podName))
			}

			framework.Logf("Successfully verified UP-18: memory.high formula is correct across %d request/limit ratios", len(cases))
		})

		g.It("should apply throttling independently when reservationPolicy is None [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-none-throttle-test"
			kubeletConfigName := "memory-qos-none-throttle-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			// None policy disables memory protection (memory.low=0) but throttling (memory.high) is still applied
			// if throttlingFactor is set. These are independent controls.
			g.By("Creating KubeletConfig with None policy and throttlingFactor=0.9")
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "None", ptr.To(0.9))
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			memoryRequest := resource.MustParse("256Mi")
			memoryLimit := resource.MustParse("512Mi")
			expectedMemoryHigh := calculateExpectedMemoryHigh(memoryRequest.Value(), memoryLimit.Value(), 0.9)

			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "none-throttle-test-pod"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: memoryRequest},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: memoryLimit},
						},
					}},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})
			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			g.By("Verifying container memory.low = 0 (None policy disables protection)")
			containerMemLow, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.low")
			o.Expect(containerMemLow).To(o.BeNumerically("==", 0),
				"Container memory.low should be 0 when reservationPolicy=None (no memory protection)")

			g.By("Verifying container memory.high is still set by throttlingFactor (independent of policy)")
			containerMemHigh, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.high")
			o.Expect(containerMemHigh).NotTo(o.BeZero(),
				"Container memory.high should be set even when reservationPolicy=None — throttling is independent of protection policy")
			o.Expect(containerMemHigh).To(o.BeNumerically("~", expectedMemoryHigh, memoryPageSize),
				fmt.Sprintf("Container memory.high should be approximately %d (throttlingFactor=0.9 is applied regardless of policy)", expectedMemoryHigh))

			framework.Logf("Successfully verified UP-20: memory.low=0 (None policy), memory.high=%d (throttling independent)", containerMemHigh)
		})

		g.It("should verify all cgroup controls at pod and container level for a Burstable pod [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-effective-state-test"
			kubeletConfigName := "memory-qos-effective-state-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			throttlingFactor := 0.9
			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(throttlingFactor))
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			memoryRequest := resource.MustParse("128Mi")
			memoryLimit := resource.MustParse("256Mi")
			expectedMemHigh := calculateExpectedMemoryHigh(memoryRequest.Value(), memoryLimit.Value(), throttlingFactor)

			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "effective-state-test-pod"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: memoryRequest},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: memoryLimit},
						},
					}},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})
			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			// Pod-level: memory.min=0, memory.low=request, memory.high=max (throttling is container-level only), memory.max=limit
			g.By("Verifying pod-level cgroup controls")
			podMemMin, err := ReadPodCgroupValue(ctx, oc, nodeName, podUID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod memory.min")
			o.Expect(podMemMin).To(o.Equal("0"), "Pod memory.min should be 0 for Burstable pod")

			podMemLow, err := ReadPodCgroupValue(ctx, oc, nodeName, podUID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod memory.low")
			podMemLowInt, err := strconv.ParseInt(podMemLow, 10, 64)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should parse pod memory.low")
			o.Expect(podMemLowInt).To(o.BeNumerically("~", memoryRequest.Value(), memoryPageSize),
				"Pod memory.low should equal memory request")

			podMemHigh, err := ReadPodCgroupValue(ctx, oc, nodeName, podUID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod memory.high")
			o.Expect(podMemHigh).To(o.Equal("max"), "Pod-level memory.high must be 'max' — throttling is container-level only (UP-09)")

			podMemMax, err := ReadPodCgroupValue(ctx, oc, nodeName, podUID, "memory.max")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read pod memory.max")
			podMemMaxInt, err := strconv.ParseInt(podMemMax, 10, 64)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should parse pod memory.max")
			o.Expect(podMemMaxInt).To(o.BeNumerically("~", memoryLimit.Value(), memoryPageSize),
				"Pod memory.max should equal memory limit")

			// Container-level: memory.min=0, memory.low=request, memory.high=formula, memory.max=limit
			g.By("Verifying container-level cgroup controls")
			containerMemMin, err := ReadContainerCgroupValue(ctx, oc, nodeName, podUID, containerID, "memory.min")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.min")
			o.Expect(containerMemMin).To(o.Equal("0"), "Container memory.min should be 0 for Burstable pod")

			containerMemLow, err := readContainerCgroupMemoryValue(ctx, oc, nodeName, podUID, containerID, "memory.low")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.low")
			o.Expect(containerMemLow).To(o.BeNumerically("~", memoryRequest.Value(), memoryPageSize),
				"Container memory.low should equal memory request")

			containerMemHighStr, err := ReadContainerCgroupValue(ctx, oc, nodeName, podUID, containerID, "memory.high")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.high")
			o.Expect(containerMemHighStr).NotTo(o.Equal("max"), "Container memory.high must not be 'max' for Burstable with throttlingFactor")
			containerMemHighInt, err := strconv.ParseInt(containerMemHighStr, 10, 64)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should parse container memory.high")
			o.Expect(containerMemHighInt).To(o.BeNumerically("~", expectedMemHigh, memoryPageSize),
				fmt.Sprintf("Container memory.high should be ~%d (formula: request + factor*(limit-request))", expectedMemHigh))

			containerMemMax, err := ReadContainerCgroupValue(ctx, oc, nodeName, podUID, containerID, "memory.max")
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read container memory.max")
			containerMemMaxInt, err := strconv.ParseInt(containerMemMax, 10, 64)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should parse container memory.max")
			o.Expect(containerMemMaxInt).To(o.BeNumerically("~", memoryLimit.Value(), memoryPageSize),
				"Container memory.max should equal memory limit")

			framework.Logf("Successfully verified UP-06: pod(min=0,low=%s,high=max,max=%s) container(min=0,low=%d,high=%d,max=%d)",
				podMemLow, podMemMax, containerMemLow, containerMemHighInt, containerMemMaxInt)
		})

		g.It("should have memory.events file with expected counter keys [Traceability:OCPSTRAT-2977]", func(ctx context.Context) {
			mcClient, err := machineconfigclient.NewForConfig(oc.KubeFramework().ClientConfig())
			o.Expect(err).NotTo(o.HaveOccurred(), "Error creating MCO client")

			testMCPName := "memory-qos-events-file-test"
			kubeletConfigName := "memory-qos-events-file-config"

			nodeName, err := GetNodeResource(ctx, oc, "memory_qos")
			o.Expect(err).NotTo(o.HaveOccurred(), "Error getting NodeResource node")
			framework.Logf("Testing on node: %s", nodeName)

			SkipIfCgroupsV1(ctx, oc, nodeName)

			var mcpConfig *CustomMCPConfig
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupCustomMCP(cleanupCtx, mcpConfig); err != nil {
					framework.Logf("Warning: MCP cleanup had errors: %v", err)
				}
			})
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				if err := CleanupKubeletConfig(cleanupCtx, mcClient, kubeletConfigName, ""); err != nil {
					framework.Logf("Warning: KubeletConfig cleanup failed: %v", err)
				}
			})

			mcpConfig, err = CreateCustomMCPForNode(ctx, oc, mcClient, testMCPName, nodeName)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should create custom MCP")

			kubeletConfig := createMemoryQoSKubeletConfig(kubeletConfigName, testMCPName, "TieredReservation", ptr.To(0.9))
			err = ApplyKubeletConfigAndWaitForMCP(ctx, mcClient, kubeletConfig, testMCPName, 15*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should apply KubeletConfig and complete MCP rollout")

			namespace := oc.Namespace()
			if namespace == "" {
				namespace = "default"
			}
			podName := "events-file-test-pod"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "test-container",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
					}},
					NodeName: nodeName,
				},
			}
			g.DeferCleanup(func() {
				cleanupCtx := context.Background()
				oc.AdminKubeClient().CoreV1().Pods(namespace).Delete(cleanupCtx, podName, metav1.DeleteOptions{})
			})
			pod = CreatePodAndWaitForRunning(ctx, oc, pod)
			podUID := string(pod.UID)
			containerID := ExtractContainerID(pod.Status.ContainerStatuses[0].ContainerID)

			g.By("Reading container memory.events file")
			events, err := readContainerMemoryEvents(ctx, oc, nodeName, podUID, containerID)
			o.Expect(err).NotTo(o.HaveOccurred(), "Should read memory.events file")
			o.Expect(events).NotTo(o.BeEmpty(), "memory.events should not be empty")

			g.By("Verifying all expected counter keys are present")
			// cgroups v2 memory.events always contains these counters (even when 0).
			for _, key := range []string{"low", "high", "max", "oom", "oom_kill"} {
				_, exists := events[key]
				o.Expect(exists).To(o.BeTrue(), "memory.events must contain counter %q", key)
				framework.Logf("memory.events[%q] = %d", key, events[key])
			}

			g.By("Verifying high counter is 0 for an idle pod")
			o.Expect(events["high"]).To(o.Equal(int64(0)),
				"memory.events[high] should be 0 for an idle pod not exceeding memory.high")

			framework.Logf("Successfully verified UP-13: memory.events keys present, high=%d oom_kill=%d",
				events["high"], events["oom_kill"])
		})
	})

// Helper functions

// createMemoryQoSKubeletConfig creates a KubeletConfig with Memory QoS settings
func createMemoryQoSKubeletConfig(name, mcpName string, reservationPolicy string, throttlingFactor *float64) *mcfgv1.KubeletConfig {
	// MemoryQoS is a kubelet feature gate, while these behavior knobs are
	// top-level KubeletConfiguration fields. There is no nested memoryQoS
	// configuration object in the upstream KubeletConfiguration API.
	var jsonStr string
	if throttlingFactor != nil {
		jsonStr = fmt.Sprintf(`{"memoryReservationPolicy":"%s","memoryThrottlingFactor":%f}`,
			reservationPolicy, *throttlingFactor)
	} else {
		jsonStr = fmt.Sprintf(`{"memoryReservationPolicy":"%s"}`,
			reservationPolicy)
	}

	return &mcfgv1.KubeletConfig{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "machineconfiguration.openshift.io/v1",
			Kind:       "KubeletConfig",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: mcfgv1.KubeletConfigSpec{
			KubeletConfig: &runtime.RawExtension{
				Raw: []byte(jsonStr),
			},
			MachineConfigPoolSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"machineconfiguration.openshift.io/pool": mcpName,
				},
			},
		},
	}
}

// verifyMemoryQoSEnabled verifies Memory QoS feature is enabled on the node
// by checking if the MemoryQoS feature gate is enabled
func verifyMemoryQoSEnabled(ctx context.Context, oc *exutil.CLI, nodeName string) {
	g.GinkgoHelper()
	g.By("Verifying Memory QoS feature is enabled")
	config, err := getKubeletConfigFromNode(ctx, oc, nodeName)
	o.Expect(err).NotTo(o.HaveOccurred(), "Should be able to read kubelet config")

	// Check if MemoryQoS feature gate is enabled
	if config.FeatureGates != nil {
		if enabled, exists := config.FeatureGates["MemoryQoS"]; exists {
			o.Expect(enabled).To(o.BeTrue(), "MemoryQoS feature gate should be enabled")
			framework.Logf("Memory QoS feature gate is enabled on node %s", nodeName)
		} else {
			framework.Logf("Warning: MemoryQoS feature gate not explicitly set on node %s (may be enabled by default)", nodeName)
		}
	}
}

// parseCgroupInt64 reads a cgroup file at the given absolute path on the node and
// parses it as int64. It handles the "max" sentinel by returning 0.
func parseCgroupInt64(ctx context.Context, oc *exutil.CLI, nodeName, path string) (int64, error) {
	raw, err := ReadCgroupFileOnNode(ctx, oc, nodeName, path)
	if err != nil {
		return 0, err
	}
	if raw == "max" {
		return 0, nil
	}
	return strconv.ParseInt(raw, 10, 64)
}

// readPodCgroupMemoryValue reads a numeric memory cgroup value for a pod
func readPodCgroupMemoryValue(ctx context.Context, oc *exutil.CLI, nodeName, podUID, cgroupFile string) (int64, error) {
	value, err := ReadPodCgroupValue(ctx, oc, nodeName, podUID, cgroupFile)
	if err != nil {
		return 0, err
	}

	// Handle "max" value
	if value == "max" {
		return 0, nil
	}

	return strconv.ParseInt(value, 10, 64)
}

// readPodCgroupMemoryString reads a string memory cgroup value for a pod (handles "max")
func readPodCgroupMemoryString(ctx context.Context, oc *exutil.CLI, nodeName, podUID, cgroupFile string) (string, error) {
	return ReadPodCgroupValue(ctx, oc, nodeName, podUID, cgroupFile)
}

// readContainerMemoryEvents reads and parses the memory.events cgroup file for a container.
// Returns a map of event name to counter value, e.g. {"high": 1895, "oom_kill": 0}.
func readContainerMemoryEvents(ctx context.Context, oc *exutil.CLI, nodeName, podUID, containerID string) (map[string]int64, error) {
	raw, err := ReadContainerCgroupValue(ctx, oc, nodeName, podUID, containerID, "memory.events")
	if err != nil {
		return nil, err
	}
	events := make(map[string]int64)
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		parts := strings.Fields(line)
		if len(parts) == 2 {
			if val, parseErr := strconv.ParseInt(parts[1], 10, 64); parseErr == nil {
				events[parts[0]] = val
			}
		}
	}
	return events, nil
}

// readContainerCgroupMemoryValue reads a numeric memory cgroup value for a container
func readContainerCgroupMemoryValue(ctx context.Context, oc *exutil.CLI, nodeName, podUID, containerID, cgroupFile string) (int64, error) {
	value, err := ReadContainerCgroupValue(ctx, oc, nodeName, podUID, containerID, cgroupFile)
	if err != nil {
		return 0, err
	}

	// Handle "max" value
	if value == "max" {
		return 0, nil
	}

	return strconv.ParseInt(value, 10, 64)
}

// calculateExpectedMemoryHigh calculates expected memory.high value
// Formula: floor[(request + throttlingFactor * (limit - request)) / pageSize] * pageSize
func calculateExpectedMemoryHigh(request, limit int64, throttlingFactor float64) int64 {
	if request == 0 {
		// BestEffort or no request case: use limit directly with throttling factor
		value := float64(limit) * throttlingFactor
		return alignToPageSize(int64(value))
	}

	value := float64(request) + throttlingFactor*float64(limit-request)
	return alignToPageSize(int64(value))
}

// alignToPageSize aligns a value to page size (4096 bytes)
func alignToPageSize(value int64) int64 {
	return (value / memoryPageSize) * memoryPageSize
}

// SkipIfCgroupsV1 skips the test if the node is using cgroups v1.
func SkipIfCgroupsV1(ctx context.Context, oc *exutil.CLI, nodeName string) {
	_, err := ExecOnNodeWithChroot(ctx, oc, nodeName, "test", "-f", "/sys/fs/cgroup/cgroup.controllers")
	if err != nil {
		g.Skip("Skipping test: node is using cgroups v1 (cgroup.controllers not found)")
	}
}

// ReadCgroupFileOnNode reads a cgroup file at an absolute path on the node.
func ReadCgroupFileOnNode(ctx context.Context, oc *exutil.CLI, nodeName, path string) (string, error) {
	output, err := ExecOnNodeWithChroot(ctx, oc, nodeName, "cat", path)
	if err != nil {
		return "", fmt.Errorf("failed to read cgroup file %s on node %s: %w", path, nodeName, err)
	}
	return strings.TrimSpace(output), nil
}

// findPodCgroupDir returns the pod-level cgroup directory by searching under kubepods.slice.
// Handles Guaranteed, Burstable, and BestEffort QoS classes which nest differently.
func findPodCgroupDir(ctx context.Context, oc *exutil.CLI, nodeName, podUID string) (string, error) {
	uidUnderscored := strings.ReplaceAll(podUID, "-", "_")
	output, err := ExecOnNodeWithChroot(ctx, oc, nodeName,
		"find", "/sys/fs/cgroup/kubepods.slice", "-maxdepth", "2",
		"-type", "d", "-name", fmt.Sprintf("*pod%s.slice", uidUnderscored))
	if err != nil {
		return "", fmt.Errorf("failed to find pod cgroup directory for uid %s: %w", podUID, err)
	}
	dirs := strings.Fields(strings.TrimSpace(output))
	if len(dirs) == 0 {
		return "", fmt.Errorf("no cgroup directory found for pod uid %s", podUID)
	}
	return dirs[0], nil
}

// ReadPodCgroupValue reads a named cgroup file from the pod-level cgroup directory.
func ReadPodCgroupValue(ctx context.Context, oc *exutil.CLI, nodeName, podUID, cgroupFile string) (string, error) {
	podDir, err := findPodCgroupDir(ctx, oc, nodeName, podUID)
	if err != nil {
		return "", err
	}
	output, err := ExecOnNodeWithChroot(ctx, oc, nodeName, "cat", fmt.Sprintf("%s/%s", podDir, cgroupFile))
	if err != nil {
		return "", fmt.Errorf("failed to read %s/%s: %w", podDir, cgroupFile, err)
	}
	return strings.TrimSpace(output), nil
}

// ReadContainerCgroupValue reads a named cgroup file from a container's cgroup directory.
// Tries CRI-O and containerd scope naming conventions.
func ReadContainerCgroupValue(ctx context.Context, oc *exutil.CLI, nodeName, podUID, containerID, cgroupFile string) (string, error) {
	podDir, err := findPodCgroupDir(ctx, oc, nodeName, podUID)
	if err != nil {
		return "", fmt.Errorf("failed to read container cgroup file for %s: %w", containerID, err)
	}
	paths := []string{
		fmt.Sprintf("%s/crio-%s.scope/%s", podDir, containerID, cgroupFile),
		fmt.Sprintf("%s/cri-containerd-%s.scope/%s", podDir, containerID, cgroupFile),
	}
	var lastErr error
	for _, cgroupPath := range paths {
		output, err := ExecOnNodeWithChroot(ctx, oc, nodeName, "cat", cgroupPath)
		if err == nil {
			return strings.TrimSpace(output), nil
		}
		lastErr = err
	}
	return "", fmt.Errorf("failed to read container cgroup file for %s: %w", containerID, lastErr)
}

// ExtractContainerID strips the runtime prefix (e.g. "containerd://") from a full container ID.
func ExtractContainerID(fullContainerID string) string {
	parts := strings.Split(fullContainerID, "//")
	if len(parts) > 1 {
		return parts[1]
	}
	return fullContainerID
}
