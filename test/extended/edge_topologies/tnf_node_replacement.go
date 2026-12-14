// TNF control-plane node replacement e2e: Ginkgo spec only (helpers live in tnf_node_replacement_*.go).
//
// Typical duration (informal): A successful run of this spec usually completes in about 40 minutes; the latest
// lab run reported 40m16s for the spec and ~44m for the full openshift-tests invocation (teardown/overhead).
// Expect roughly 35–45 minutes (±5 minutes) depending on cluster load, Ironic, and etcd recovery timing.
package edge_topologies

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	etcdv1 "github.com/openshift/api/etcd/v1"
	"github.com/openshift/origin/test/extended/edge_topologies/utils"
	"github.com/openshift/origin/test/extended/edge_topologies/utils/apis"
	"github.com/openshift/origin/test/extended/edge_topologies/utils/core"
	"github.com/openshift/origin/test/extended/etcd/helpers"
	exutil "github.com/openshift/origin/test/extended/util"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2e "k8s.io/kubernetes/test/e2e/framework"
)

var _ = g.Describe("[sig-etcd][apigroup:config.openshift.io][Suite:openshift/two-node][Slow][Serial][Disruptive][Requires:HypervisorSSHConfig] TNF", func() {
	var (
		testConfig TNFTestConfig
		oc         = exutil.NewCLIWithoutNamespace("").AsAdmin()
	)
	defer g.GinkgoRecover()
	g.BeforeEach(func() {
		// Set klog verbosity to 2 for detailed logging if not already set by user
		if vFlag := flag.Lookup("v"); vFlag != nil {
			// Only set if the flag hasn't been explicitly set by the user (still has default value)
			if vFlag.Value.String() == "0" {
				if err := flag.Set("v", "2"); err != nil {
					e2e.Logf("WARNING: Failed to set klog verbosity: %v", err)
				} else {
					e2e.Logf("Set klog verbosity to 2 for detailed logging")
				}
			} else {
				e2e.Logf("Using user-specified klog verbosity: %s", vFlag.Value.String())
			}
		}

		// Skip if cluster topology doesn't match
		utils.SkipIfNotTopology(oc, configv1.DualReplicaTopologyMode)

		// Create etcd client factory for validation
		etcdClientFactory := helpers.NewEtcdClientFactory(oc.KubeClient())

		// Check cluster health (includes etcd validation and node count) before running disruptive test
		// If unhealthy, this will skip and record for meta test to fail the suite
		e2e.Logf("Checking cluster health before running disruptive node replacement test")
		beStart := time.Now()
		utils.SkipIfClusterIsNotHealthy(oc, etcdClientFactory)
		utils.SkipIfPacemakerHealthCheckBaselineNotReady(oc)
		e2e.Logf("Cluster health check passed: all operators healthy and all nodes ready")
		e2e.Logf("[stage timing] BeforeEach cluster health precondition: %v (SkipIfClusterIsNotHealthy: nodes+CO via IsClusterHealthyWithTimeout cap %v each; etcd/CEO checks cap %v; CO monitor poll %v inside IsClusterHealthyWithTimeout)",
			time.Since(beStart), utils.PreconditionClusterHealthyTimeout, utils.PreconditionEtcdHealthyTimeout, utils.FiveSecondPollInterval)

		beStart = time.Now()
		setupTestEnvironment(&testConfig, oc)
		e2e.Logf("[stage timing] BeforeEach setupTestEnvironment: %v (no poll timeout; hypervisor/node discovery)", time.Since(beStart))
		testConfig.Execution.SetupCompleted = true

		g.By("Suspending image pruning during node replacement")
		originalSuspend, err := runTNFOC(context.Background(), oc, "get", "imagepruner/cluster", "-o=jsonpath={.spec.suspend}")
		o.Expect(err).NotTo(o.HaveOccurred())
		if originalSuspend == "" {
			originalSuspend = "null"
		}
		g.DeferCleanup(func() error {
			g.By("Restoring the image-pruner suspension setting")
			_, err := runTNFOC(context.Background(), oc, "patch", "imagepruner/cluster", "--type=merge", "-p", fmt.Sprintf(`{"spec":{"suspend":%s}}`, originalSuspend))
			return err
		})
		_, err = runTNFOC(context.Background(), oc, "patch", "imagepruner/cluster", "--type=merge", "-p", `{"spec":{"suspend":true}}`)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Eventually(func() error {
			ctx, cancel := context.WithTimeout(context.Background(), shortK8sClientTimeout)
			defer cancel()
			cronJob, err := oc.AdminKubeClient().BatchV1().CronJobs("openshift-image-registry").Get(ctx, "image-pruner", metav1.GetOptions{})
			if err != nil {
				return err
			}
			if cronJob.Spec.Suspend == nil || !*cronJob.Spec.Suspend || len(cronJob.Status.Active) != 0 {
				return fmt.Errorf("waiting for image-pruner suspension and active Jobs to finish")
			}
			return nil
		}, 2*time.Minute, utils.FiveSecondPollInterval).Should(o.Succeed())
	})

	g.AfterEach(func() {
		// Best-effort cleanup only: restore from backup when available, tidy SSH known_hosts, and poll for
		// healthy cluster operators. We log warnings on failure but do not fail the spec—recovery may be
		// incomplete if the cluster or hypervisor is left in a bad state.
		// Short-circuit if BeforeEach skipped before test setup completed
		// (e.g., due to precondition failures like unhealthy cluster)
		if !testConfig.Execution.SetupCompleted {
			e2e.Logf("Test was skipped before setup completed, skipping AfterEach cleanup")
			return
		}

		// Always attempt recovery if we have backup data
		if testConfig.Execution.GlobalBackupDir != "" {
			g.By("Attempting cluster recovery from backup")
			aeRecoverStart := time.Now()
			if recErr := recoverClusterFromBackup(&testConfig, oc); recErr != nil {
				e2e.Logf("WARNING: Cluster recovery stopped early: %v", recErr)
			}
			e2e.Logf("[stage timing] AfterEach recoverClusterFromBackup: %v (no poll timeout)", time.Since(aeRecoverStart))
		}
		// Clean up target node known_hosts only if it was created (after reprovisioning)
		if testConfig.TargetNode.KnownHostsPath != "" {
			core.CleanupRemoteKnownHostsFile(&testConfig.Hypervisor.Config, testConfig.Hypervisor.KnownHostsPath, testConfig.TargetNode.KnownHostsPath)
		}
		core.CleanupRemoteKnownHostsFile(&testConfig.Hypervisor.Config, testConfig.Hypervisor.KnownHostsPath, testConfig.SurvivingNode.KnownHostsPath)
		core.CleanupLocalKnownHostsFile(&testConfig.Hypervisor.Config, testConfig.Hypervisor.KnownHostsPath)

		// Wait for cluster operators to become healthy (regardless of test success/failure)
		g.By("Waiting for cluster operators to become healthy")
		e2e.Logf("Waiting up to %v for all cluster operators to become healthy", clusterOperatorStabilizationTimeout)
		aeCOStart := time.Now()
		err := core.PollUntil(func() (bool, error) {
			if err := utils.IsClusterHealthyWithTimeout(oc, utils.ThirtySecondPollInterval); err != nil {
				e2e.Logf("Cluster not yet healthy: %v", err)
				return false, nil
			}
			e2e.Logf("All cluster operators are healthy")
			return true, nil
		}, clusterOperatorStabilizationTimeout, utils.ThirtySecondPollInterval, "cluster operators to become healthy")
		e2e.Logf("[stage timing] AfterEach cluster operators healthy poll: %v (timeout cap: %v, poll: %v)", time.Since(aeCOStart), clusterOperatorStabilizationTimeout, utils.ThirtySecondPollInterval)
		if err != nil {
			e2e.Logf("WARNING: Cluster operators did not become healthy within %v: %v", clusterOperatorStabilizationTimeout, err)
			e2e.Logf("This may indicate the cluster is still recovering from the disruptive test")
		}
	})

	g.It("cluster recovers when a permanently failed node needing manual recovery is replaced", func() {
		initNodeReplacementLogDir(&testConfig)
		defer startCEOLogCapture(testConfig.Execution.NodeReplacementLogDir)()

		g.By("Capturing the original Node identity before backup and VM destruction")
		o.Eventually(func() error {
			return capturePreReplacementNodeIdentity(oc, &testConfig)
		}, 3*time.Minute, utils.FiveSecondPollInterval).Should(o.Succeed(), "capture identity before registering recovery from backup")

		stageStart := time.Now()

		g.By("Backing up the target node's configuration")
		backupDir := backupTargetNodeConfiguration(&testConfig, oc)
		testConfig.Execution.GlobalBackupDir = backupDir // Store globally for recovery
		e2e.Logf("[stage timing] Backing up target node configuration: %v (no poll timeout; hypervisor backup)", time.Since(stageStart))
		stageStart = time.Now()

		g.By("Tracing OVN chassis vs host OVS (node-chassis-id follows local OVS when the Node name is reused)")
		logPreDestroyOVNChassisTrace(&testConfig, oc)
		e2e.Logf("[stage timing] Pre-destroy OVS identity (SSH + API): %v", time.Since(stageStart))
		stageStart = time.Now()

		g.By("Destroying the target VM")
		destroyVM(&testConfig)
		e2e.Logf("[stage timing] Destroying target VM: %v (no poll timeout; virsh/SSH)", time.Since(stageStart))
		stageStart = time.Now()

		g.By("Waiting for etcd to stop on the surviving node")
		waitForEtcdToStop(&testConfig)
		e2e.Logf("[stage timing] Waiting for etcd to stop: %v (timeout cap: %v)", time.Since(stageStart), etcdThreeMinutePollTimeout)
		stageStart = time.Now()

		g.By("Restoring etcd quorum on surviving node")
		restoreEtcdQuorum(&testConfig, oc)
		e2e.Logf("[stage timing] Restoring etcd quorum: %v (phase1 etcd start cap: %v, phase2 %d×%v)", time.Since(stageStart), etcdPhase1StartAfterStonithTimeout, stonithCleanupMaxAttempts, stonithCleanupRoundTimeout)
		stageStart = time.Now()

		// The accepted offline/insufficient degraded reasons are derived from a non-stale
		// PacemakerCluster snapshot, so wait for one before inspecting the snapshot's node details.
		g.By("Verifying PacemakerHealthCheckDegraded=True after node destruction")
		o.Eventually(func() error {
			degraded, message, degradedErr := apis.IsPacemakerHealthCheckDegraded(oc)
			if degradedErr != nil {
				return degradedErr
			}
			if !degraded {
				return fmt.Errorf("PacemakerHealthCheckDegraded is not True")
			}
			if !strings.Contains(message, "is offline") && !strings.Contains(message, "Insufficient nodes in cluster") {
				return fmt.Errorf("PacemakerHealthCheckDegraded message %q does not report an offline or removed node", message)
			}
			return nil
		}, apis.PacemakerDegradedDetectionTimeout, 10*time.Second).ShouldNot(o.HaveOccurred(),
			"PacemakerHealthCheckDegraded should be True with an offline-node or insufficient-nodes reason after node destruction and quorum restore")

		g.By("Verifying PacemakerCluster CR shows the target node offline or removed")
		o.Eventually(func() error {
			pc, pcErr := apis.GetPacemakerCluster(oc)
			if pcErr != nil {
				return pcErr
			}
			if pc == nil || pc.Status.Nodes == nil || len(*pc.Status.Nodes) == 0 {
				return fmt.Errorf("PacemakerCluster status nodes are not populated")
			}
			for _, node := range *pc.Status.Nodes {
				if node.NodeName == testConfig.TargetNode.Name {
					return apis.ExpectNodeOnlineFalse(pc, testConfig.TargetNode.Name)
				}
			}
			if err := apis.ExpectNodeCondition(pc, testConfig.SurvivingNode.Name, etcdv1.NodeOnlineConditionType, metav1.ConditionTrue); err != nil {
				return err
			}
			return apis.ExpectNodeMember(pc, testConfig.SurvivingNode.Name)
		}, 2*time.Minute, utils.FiveSecondPollInterval).ShouldNot(o.HaveOccurred(),
			"Target node should show Online=False or be absent from populated PacemakerCluster status after destruction")

		g.By("Deleting OpenShift node references")
		deleteNodeReferences(&testConfig, oc)
		e2e.Logf("[stage timing] Deleting node references (BMH/Machine/Node + OVN SB chassis-del + etcd/KAS nodeStatus + installer pods): %v (BMH/Machine delete wait: %v, poll: %v)", time.Since(stageStart), bmhMachineDeleteWaitTimeout, bmhMachineDeletePollInterval)
		stageStart = time.Now()

		g.By("Recreating the target VM using backed up configuration")
		recreateTargetVM(&testConfig, backupDir)
		e2e.Logf("[stage timing] Recreating target VM: %v (VM start timeout: %v)", time.Since(stageStart), vmLibvirtRunningTimeout)
		stageStart = time.Now()

		g.By("Provisioning the target node with Ironic")
		provisionTargetNodeWithIronic(&testConfig, oc)
		e2e.Logf("[stage timing] Provisioning with Ironic (BMH create + wait): %v (timeout: %v)", time.Since(stageStart), bmhProvisioningTimeout)
		stageStart = time.Now()

		g.By("Waiting for Machine to have nodeRef (Node object created)")
		waitForMachineToHaveNodeRef(&testConfig, oc, machineNodeRefWaitTimeout)
		e2e.Logf("[stage timing] Waiting for Machine nodeRef: %v (timeout cap: %v, poll: %v)", time.Since(stageStart), machineNodeRefWaitTimeout, machineNodeRefPollInterval)
		stageStart = time.Now()

		// Capture Node creation time for update-setup job pod timestamp filter.
		// CEO may create the job as soon as the Node object exists (even before Ready),
		// so we use creation time rather than Ready time as the minimum pod timestamp.
		nodeGetCtx, nodeGetCancel := context.WithTimeout(context.Background(), shortK8sClientTimeout)
		node, err := oc.AdminKubeClient().CoreV1().Nodes().Get(nodeGetCtx, testConfig.TargetNode.Name, metav1.GetOptions{})
		nodeGetCancel()
		o.Expect(err).To(o.BeNil(), "Expected to get replacement Node %s after Machine has nodeRef", testConfig.TargetNode.Name)
		o.Expect(testConfig.Execution.PreReplacementNodeUID).NotTo(o.BeEmpty())
		o.Expect(string(node.UID)).NotTo(o.Equal(testConfig.Execution.PreReplacementNodeUID), "Replacement must create a new Node identity")
		nodeCreatedTime := node.CreationTimestamp.Time
		e2e.Logf("Replacement Node %s created at %v (will use as minimum pod creation time for update-setup job)", testConfig.TargetNode.Name, nodeCreatedTime.UTC())

		// cluster-machine-approver may leave Pending kube-apiserver-client-kubelet CSRs for same-node-name
		// replacements (known product bug; add OCPBUGS-xxxx to apis.WaitForAndApproveNodeBootstrapperCSR when filed).
		g.By("Waiting for node CSR to be approved (approving node-bootstrapper CSR if machine-approver has not)")
		o.Expect(apis.WaitForAndApproveNodeBootstrapperCSR(context.Background(), oc, testConfig.TargetNode.Name, csrApprovalWaitTimeout)).To(o.Succeed(), "Approve node-bootstrapper CSR for replacement node when machine-approver has not (reused node name)")
		e2e.Logf("[stage timing] CSR approval: %v (timeout cap: %v)", time.Since(stageStart), csrApprovalWaitTimeout)
		stageStart = time.Now()

		g.By("Waiting for the replacement node to become Ready (network and containers)")
		readyTime, err := waitForNodeRecovery(&testConfig, oc, nodeReadyAfterCSRTimeout, utils.ThirtySecondPollInterval)
		o.Expect(err).To(o.BeNil(), "Expected replacement node %s to appear and become Ready", testConfig.TargetNode.Name)
		e2e.Logf("[stage timing] Node Ready: %v (timeout cap: %v, poll: %v)", time.Since(stageStart), nodeReadyAfterCSRTimeout, utils.ThirtySecondPollInterval)
		e2e.Logf("Node created at %v, became Ready at %v (delta: %v)", nodeCreatedTime.UTC(), readyTime.UTC(), readyTime.Sub(nodeCreatedTime))
		stageStart = time.Now()

		g.By("Bumping kube-apiserver / KCM / scheduler revision so static pod installers re-run on the replaced node")
		forceStaticPodRevisionBump(oc)
		e2e.Logf("[stage timing] Static pod revision bump: %v (includes settle sleep cap: %v between Trace and Normal patches)", time.Since(stageStart), staticPodRevisionBumpSettleWait)

		g.By("Preparing SSH known_hosts on hypervisor for the replacement node (static manifest check via SSH)")
		khStageStart := time.Now()
		targetKH, khErr := core.PrepareRemoteKnownHostsFile(testConfig.TargetNode.IP, &testConfig.Hypervisor.Config, testConfig.Hypervisor.KnownHostsPath)
		o.Expect(khErr).To(o.BeNil(), "Prepare known_hosts on hypervisor for replacement node %s (%s) for SSH manifest check", testConfig.TargetNode.Name, testConfig.TargetNode.IP)
		testConfig.TargetNode.KnownHostsPath = targetKH
		e2e.Logf("[stage timing] SSH known_hosts prep (replacement node): %v (no poll timeout)", time.Since(khStageStart))
		stageStart = time.Now()

		g.By("Assert replacement host OVS differs from pre-replace chassis (stale annotation implies same host OVS, not stale API)")
		assertReplacementOVSNotPreReplaceIdentity(&testConfig, oc)
		e2e.Logf("[stage timing] Replacement host OVS freshness assert: %v", time.Since(stageStart))
		stageStart = time.Now()

		g.By("Verifying control-plane static pod manifests exist on the replacement node (apiserver, KCM, scheduler) via SSH")
		err = waitForControlPlaneStaticPodManifestsOnNode(&testConfig, testConfig.TargetNode.Name)
		o.Expect(err).To(o.BeNil(), "Replacement node %s must have kube-apiserver, kube-controller-manager, and kube-scheduler static pod manifests under /etc/kubernetes/manifests after revision bump; missing manifests mean installers have not written them yet",
			testConfig.TargetNode.Name)
		e2e.Logf("[stage timing] Static pod manifests on replacement node (SSH poll): %v (timeout cap: %v, poll: %v)", time.Since(stageStart), staticPodManifestsWaitTimeout, staticPodManifestsPollInterval)
		stageStart = time.Now()

		g.By("Verifying east-west connectivity (surviving node -> replacement node)")
		resetStalePNCC(oc, testConfig.SurvivingNode.Name, testConfig.TargetNode.Name)
		err = waitForEastWestConnectivity(oc, testConfig.SurvivingNode.Name, testConfig.TargetNode.Name, eastWestConnectivityTimeout)
		if err != nil {
			e2e.Logf("[east-west] Initial check failed after %v: %v — attempting OVN-K recovery", time.Since(stageStart), err)
			if recoveryErr := recoverOVNKForNodeReplacement(oc, testConfig.SurvivingNode.Name, testConfig.TargetNode.Name); recoveryErr != nil {
				e2e.Logf("[east-west] OVN-K recovery failed: %v", recoveryErr)
			} else {
				e2e.Logf("[east-west] OVN-K recovery succeeded, waiting %v for dataplane to settle", ovnkubeRestartSettleWait)
				time.Sleep(ovnkubeRestartSettleWait)
				resetStalePNCC(oc, testConfig.SurvivingNode.Name, testConfig.TargetNode.Name)
				err = waitForEastWestConnectivity(oc, testConfig.SurvivingNode.Name, testConfig.TargetNode.Name, eastWestConnectivityTimeout)
			}
		}
		o.Expect(err).To(o.BeNil(), "East-west connectivity from %s to %s failed; check PodNetworkConnectivityCheck and ovnkube-node/control-plane pods (deleteNodeReferences cleared SB chassis for deleted node)",
			testConfig.SurvivingNode.Name, testConfig.TargetNode.Name)
		e2e.Logf("[stage timing] East-west connectivity: %v (timeout cap: %v, poll: %v)", time.Since(stageStart), eastWestConnectivityTimeout, eastWestConnectivityPollInterval)
		stageStart = time.Now()

		g.By("Verifying OVN SB port_bindings for both nodes (each node's chassis has pod bindings visible from the other)")
		verifyOVNSBPortBindingsAfterNodeReplacement(oc, testConfig.SurvivingNode.Name, testConfig.TargetNode.Name)
		e2e.Logf("[stage timing] OVN SB port_bindings check: %v (each ovn-sbctl list uses API/exec context cap: %v)", time.Since(stageStart), shortK8sClientTimeout)
		stageStart = time.Now()

		g.By("Restoring pacemaker cluster configuration")
		restorePacemakerCluster(&testConfig, oc, nodeCreatedTime)
		e2e.Logf("[stage timing] Restoring pacemaker cluster (total): %v (see sub-lines from restorePacemakerCluster for CEO job vs pcs online caps)", time.Since(stageStart))
		stageStart = time.Now()

		g.By("Waiting for PacemakerHealthCheckDegraded to clear after full node replacement")
		o.Expect(apis.WaitForPacemakerHealthCheckCleared(oc, 5*time.Minute)).
			ShouldNot(o.HaveOccurred(), "PacemakerHealthCheckDegraded should clear after pacemaker cluster is restored")

		g.By("Verifying PacemakerCluster CR shows replacement node as member with fencing available")
		o.Eventually(func() error {
			pc, pcErr := apis.GetPacemakerCluster(oc)
			if pcErr != nil {
				return pcErr
			}
			if err := apis.ExpectNodeMember(pc, testConfig.TargetNode.Name); err != nil {
				return err
			}
			return apis.ExpectNodeCondition(
				pc, testConfig.TargetNode.Name,
				etcdv1.NodeFencingAvailableConditionType,
				metav1.ConditionTrue,
			)
		}, 5*time.Minute, 10*time.Second).ShouldNot(o.HaveOccurred(),
			"Replacement node should be a member with fencing available in PacemakerCluster CR")

		g.By("Verifying the cluster is fully restored")
		verifyRestoredCluster(&testConfig, oc)
		e2e.Logf("[stage timing] Verify cluster restored (total): %v (see sub-lines for CO monitor cap)", time.Since(stageStart))

		g.By("Successfully completed node replacement process")
		e2e.Logf("Node replacement process completed. Backup files created in: %s", backupDir)
	})
})
