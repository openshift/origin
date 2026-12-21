package edge_topologies

import (
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	v1 "github.com/openshift/api/config/v1"
	"github.com/openshift/origin/test/extended/edge_topologies/utils"
	"github.com/openshift/origin/test/extended/edge_topologies/utils/apis"
	"github.com/openshift/origin/test/extended/edge_topologies/utils/core"
	"github.com/openshift/origin/test/extended/edge_topologies/utils/services"
	"github.com/openshift/origin/test/extended/etcd/helpers"
	exutil "github.com/openshift/origin/test/extended/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/kubernetes/test/e2e/framework"
)

const (
	etcdResourceRecoveryTimeout = 5 * time.Minute  // Time for etcd-clone to restart and stabilize
	longRecoveryTimeout         = 10 * time.Minute // Time for container kill or standby/unstandby recovery
	crmAttributeName            = "learner_node"   // The CRM attribute under test
	pcsWaitTimeout              = 120              // Seconds for pcs --wait flag
	etcdCloneResource           = "etcd-clone"     // Pacemaker clone resource name

	// activeCountLogPattern is the pacemaker log message emitted when get_truly_active_resources_count()
	// is called during the start and stop actions.
	activeCountLogPattern = "active etcd resources"
	// unexpectedCountError is the error message that should NOT appear after a disable/enable cycle.
	unexpectedCountError = "Unexpected active resource count"

	// stoppingResourcesLogPattern is the pacemaker log message emitted by leave_etcd_member_list()
	// when it counts how many etcd resources are stopping concurrently.
	stoppingResourcesLogPattern = "stopping etcd resources"
	// delayStopLogPattern is the pacemaker log message emitted when the alphabetically second
	// node delays its stop to prevent simultaneous etcd member removal and WAL corruption.
	delayStopLogPattern = "delaying stop for"
)

// learnerCleanupResult holds the parsed output from the disable/enable cycle script.
type learnerCleanupResult struct {
	// StopQueryRC is the return code of crm_attribute --query after the stop operation.
	// RC=6 with "No such device or address" means the attribute was successfully cleared.
	StopQueryRC     string
	StopQueryResult string
	// StartQueryRC is the return code of crm_attribute --query after the start operation.
	StartQueryRC     string
	StartQueryResult string
	// RawOutput is the full script output for diagnostics.
	RawOutput string
}

// isAttributeCleared returns true if the crm_attribute query indicates the attribute was deleted.
// When the attribute doesn't exist, crm_attribute returns RC=6 and prints "No such device or address".
func isAttributeCleared(rc, result string) bool {
	return rc == "6" || strings.Contains(result, "No such device or address")
}

// pcsDisableScript returns a bash snippet that disables a resource and exits on failure.
// On failure it re-enables the resource as a safety net before exiting.
func pcsDisableScript(resource string, timeout int) string {
	return fmt.Sprintf(`sudo pcs resource disable %[1]s --wait=%[2]d
		DISABLE_RC=$?
		if [ $DISABLE_RC -ne 0 ]; then
			echo "DISABLE_FAILED"
			sudo pcs resource enable %[1]s --wait=%[2]d 2>/dev/null || true
			exit 1
		fi`, resource, timeout)
}

// pcsEnableScript returns a bash snippet that enables a resource and exits on failure.
func pcsEnableScript(resource string, timeout int) string {
	return fmt.Sprintf(`sudo pcs resource enable %s --wait=%d
		ENABLE_RC=$?
		if [ $ENABLE_RC -ne 0 ]; then
			echo "ENABLE_FAILED"
			exit 1
		fi`, resource, timeout)
}

// queryCRMAttributeScript returns a bash snippet that queries an attribute and echoes
// the result with the given label prefix (e.g. "STOP" → "STOP_RC=...", "STOP_RESULT=...").
func queryCRMAttributeScript(attr, label string) string {
	return fmt.Sprintf(`%[1]s_RESULT=$(sudo crm_attribute --query --name %[2]s 2>&1); %[1]s_RC=$?
		echo "%[1]s_RC=${%[1]s_RC}"
		echo "%[1]s_RESULT=${%[1]s_RESULT}"`, label, attr)
}

// injectCRMAttributeScript returns a bash snippet that sets a CRM attribute to the given value.
func injectCRMAttributeScript(attr, value string) string {
	return fmt.Sprintf(`sudo crm_attribute --name %s --update %s`, attr, value)
}

// runDisableEnableCycle executes the full disable/enable cycle as a single compound command.
//
// This must run as one bash invocation because disabling etcd-clone stops etcd, which brings
// down the API server — no new debug containers can be created until etcd is re-enabled.
// The debug pod is created while the API is still up; the bash process then runs locally on
// the node and does not need the API for subsequent commands.
//
// The initial inject is also included in the compound command because the resource agent's
// monitor action calls reconcile_member_state() which clears learner_node every 30s when 2 voting members exist.
// A separate inject would be race-conditioned by the monitor.
//
// The script performs:
//  1. Inject stale learner_node attribute
//  2. Disable etcd-clone (waits for stop to complete)
//  3. Query learner_node attribute (should be cleared by the resource agent's stop action)
//  4. Re-inject the stale learner_node attribute
//  5. Enable etcd-clone (waits for start to complete)
//  6. Query learner_node attribute (should be cleared by the resource agent's start action)
func runDisableEnableCycle(oc *exutil.CLI, nodeName string) (learnerCleanupResult, error) {
	script := strings.Join([]string{
		injectCRMAttributeScript(crmAttributeName, nodeName),
		pcsDisableScript(etcdCloneResource, pcsWaitTimeout),
		queryCRMAttributeScript(crmAttributeName, "STOP"),
		injectCRMAttributeScript(crmAttributeName, nodeName),
		pcsEnableScript(etcdCloneResource, pcsWaitTimeout),
		queryCRMAttributeScript(crmAttributeName, "START"),
	}, "\n")

	output, err := exutil.DebugNodeRetryWithOptionsAndChroot(
		oc, nodeName, "default", "bash", "-c", script)
	framework.Logf("Disable/enable cycle output:\n%s", output)

	// err may be non-nil if the debug container cleanup fails while etcd is down.
	// The actual test results are captured in stdout.
	if err != nil {
		framework.Logf("Disable/enable cycle returned error (may be expected due to API disruption): %v", err)
	}

	return learnerCleanupResult{
		StopQueryRC:      extractValue(output, "STOP_RC="),
		StopQueryResult:  extractValue(output, "STOP_RESULT="),
		StartQueryRC:     extractValue(output, "START_RC="),
		StartQueryResult: extractValue(output, "START_RESULT="),
		RawOutput:        output,
	}, err
}

// extractValue finds a line starting with the given prefix and returns the value after it.
func extractValue(output, prefix string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	return ""
}

// getMigrationThreshold retrieves the current migration-threshold for the etcd primitive resource.
// Returns the value (e.g. "INFINITY", "5") if explicitly set, or "" if using the cluster default.
func getMigrationThreshold(oc *exutil.CLI, nodeName string) (string, error) {
	output, err := exutil.DebugNodeRetryWithOptionsAndChroot(
		oc, nodeName, "default", "bash", "-c",
		"sudo crm_resource --resource etcd --meta --get-parameter migration-threshold 2>/dev/null; echo RC=$?")
	rc := extractValue(output, "RC=")
	if rc == "6" {
		return "", nil
	}
	if err != nil || rc != "0" {
		return "", fmt.Errorf("could not read etcd migration-threshold: %v (output: %s)", err, output)
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "RC=") {
			return line, nil
		}
	}
	return "", nil
}

// setMigrationThreshold sets the migration-threshold meta attribute on the etcd primitive resource.
func setMigrationThreshold(oc *exutil.CLI, nodeName, value string) error {
	cmd := fmt.Sprintf("sudo crm_resource --resource etcd --meta --set-parameter migration-threshold --parameter-value %s", value)
	output, err := exutil.DebugNodeRetryWithOptionsAndChroot(
		oc, nodeName, "default", "bash", "-c", cmd)
	if err != nil {
		return fmt.Errorf("failed to set migration-threshold to %s: %v (output: %s)", value, err, output)
	}
	framework.Logf("Set etcd migration-threshold to %s", value)
	return nil
}

// restoreMigrationThreshold restores etcd migration-threshold to its original value (best-effort).
// If originalValue is empty (was not explicitly set), removes the override entirely.
func restoreMigrationThreshold(oc *exutil.CLI, nodeName, originalValue string) {
	var cmd string
	if originalValue == "" {
		cmd = "sudo crm_resource --resource etcd --meta --delete-parameter migration-threshold 2>/dev/null; true"
	} else {
		cmd = fmt.Sprintf("sudo crm_resource --resource etcd --meta --set-parameter migration-threshold --parameter-value %s 2>/dev/null; true", originalValue)
	}
	if _, err := exutil.DebugNodeRetryWithOptionsAndChroot(
		oc, nodeName, "default", "bash", "-c", cmd); err != nil {
		framework.Logf("Warning: failed to restore migration-threshold: %v", err)
	}
}

// verifyEtcdCloneStartedOnAllNodes checks that pcs status shows etcd-clone Started on all given nodes.
// Clone resources use the format "Started: [ node1 node2 ]", so we extract the etcd-clone section
// and look for each node name on a "Started" line within that section.
func verifyEtcdCloneStartedOnAllNodes(oc *exutil.CLI, execNodeName string, nodes []corev1.Node) error {
	statusOutput, err := exutil.DebugNodeRetryWithOptionsAndChroot(
		oc, execNodeName, "default", "bash", "-c", "sudo pcs status")
	if err != nil {
		return fmt.Errorf("failed to get pcs status: %v", err)
	}
	etcdIdx := strings.Index(statusOutput, "etcd-clone")
	if etcdIdx == -1 {
		return fmt.Errorf("etcd-clone not found in pcs status:\n%s", statusOutput)
	}
	// Scope parsing to the etcd-clone resource block only, stopping at the next
	// resource header or blank line to avoid matching unrelated "Started" lines.
	etcdLines := strings.Split(statusOutput[etcdIdx:], "\n")
	var etcdSection strings.Builder
	etcdSection.WriteString(etcdLines[0])
	for _, line := range etcdLines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || (strings.HasSuffix(trimmed, ":") && !strings.Contains(line, "Started")) {
			break
		}
		etcdSection.WriteString("\n")
		etcdSection.WriteString(line)
	}
	sectionStr := etcdSection.String()
	for _, node := range nodes {
		found := false
		for _, line := range strings.Split(sectionStr, "\n") {
			if strings.Contains(line, "Started") && strings.Contains(line, node.Name) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("etcd-clone not Started on %s, status:\n%s", node.Name, statusOutput)
		}
	}
	framework.Logf("Final pcs status:\n%s", statusOutput)
	return nil
}

// runSimpleDisableEnableCycle disables and re-enables etcd-clone as a single compound command.
// Returns the combined output. The error may be non-nil due to API disruption while etcd is down.
func runSimpleDisableEnableCycle(oc *exutil.CLI, nodeName string) string {
	script := strings.Join([]string{
		pcsDisableScript(etcdCloneResource, pcsWaitTimeout),
		pcsEnableScript(etcdCloneResource, pcsWaitTimeout),
		`echo "CYCLE_COMPLETE"`,
	}, "\n")

	output, err := exutil.DebugNodeRetryWithOptionsAndChroot(
		oc, nodeName, "default", "bash", "-c", script)
	framework.Logf("Disable/enable cycle output:\n%s", output)

	if err != nil {
		framework.Logf("Disable/enable cycle returned error (may be expected due to API disruption): %v", err)
	}

	o.Expect(output).To(o.ContainSubstring("CYCLE_COMPLETE"),
		"Script must run to completion — if missing, the debug pod may have failed silently")
	o.Expect(output).NotTo(o.ContainSubstring("DISABLE_FAILED"),
		"pcs resource disable should succeed")
	o.Expect(output).NotTo(o.ContainSubstring("ENABLE_FAILED"),
		"pcs resource enable should succeed")

	return output
}

// checkPacemakerLogFound checks whether at least one node's pacemaker log contains the given pattern.
// Returns true if found. If baselines is non-nil, only log lines after each node's baseline are considered.
func checkPacemakerLogFound(oc *exutil.CLI, nodes []corev1.Node, pattern, description string, baselines map[string]string) bool {
	for _, node := range nodes {
		logOutput, logErr := services.PcsLogGrepViaDebug(oc, node.Name, pattern, baselines[node.Name])
		if logErr != nil {
			framework.Logf("Warning: failed to grep pacemaker log on %s: %v", node.Name, logErr)
			continue
		}
		if strings.TrimSpace(logOutput) != "" {
			framework.Logf("%s on %s:\n%s", description, node.Name, logOutput)
			return true
		}
	}
	return false
}

// expectPacemakerLogFound verifies that at least one node's pacemaker log contains the given pattern.
// If baselines is non-nil, only log lines after each node's baseline line count are considered.
func expectPacemakerLogFound(oc *exutil.CLI, nodes []corev1.Node, pattern, description string, baselines map[string]string) {
	o.Expect(checkPacemakerLogFound(oc, nodes, pattern, description, baselines)).To(o.BeTrue(),
		fmt.Sprintf("Expected at least one node's pacemaker log to contain %s", description))
}

// killEtcdViaSSH kills the etcd container on the given node using two-hop SSH
// (test runner → hypervisor → node) instead of oc debug. This avoids the
// API-dependency problem where killing etcd degrades the API that oc debug
// relies on (OCPBUGS-100070).
func killEtcdViaSSH(node *corev1.Node) {
	sshCfg := exutil.GetHypervisorConfig()
	o.Expect(sshCfg).ToNot(o.BeNil(), "hypervisor config must be available")

	hypervisorConfig := core.SSHConfig{
		IP:             sshCfg.HypervisorIP,
		User:           sshCfg.SSHUser,
		PrivateKeyPath: sshCfg.PrivateKeyPath,
	}
	_, err := os.Stat(hypervisorConfig.PrivateKeyPath)
	o.Expect(err).NotTo(o.HaveOccurred(), "hypervisor SSH private key must exist at %s", hypervisorConfig.PrivateKeyPath)

	knownHostsPath, err := core.PrepareLocalKnownHostsFile(&hypervisorConfig)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to prepare hypervisor known hosts")

	nodeIP := utils.GetNodeInternalIP(node)
	o.Expect(nodeIP).NotTo(o.BeEmpty(), "node %s must have an internal IP", node.Name)

	remoteKnownHostsPath, err := core.PrepareRemoteKnownHostsFile(nodeIP, &hypervisorConfig, knownHostsPath)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to prepare remote known hosts for %s", node.Name)

	stdout, stderr, err := core.ExecuteRemoteSSHCommand(nodeIP,
		"sudo podman kill etcd 2>/dev/null",
		&hypervisorConfig, knownHostsPath, remoteKnownHostsPath)
	o.Expect(err).NotTo(o.HaveOccurred(),
		"failed to kill etcd on %s via SSH (stdout: %s, stderr: %s)", node.Name, stdout, stderr)
	framework.Logf("Killed etcd on %s via SSH (stdout: %s)", node.Name, strings.TrimSpace(stdout))
}

// pacemakerDegradedObserver polls PacemakerHealthCheckDegraded in a background
// goroutine so a test can detect a transient degraded state that Pacemaker
// recovers from before it becomes observable. The PacemakerCluster CR (and thus
// a blocking WaitForPacemakerHealthCheckDegraded call) is only refreshed by a
// once-per-minute status-collector CronJob snapshot; when the resource agent's
// own out-of-band detection and restart of a killed etcd container complete
// faster than that, the fault can be fully recovered within a single snapshot
// gap and never be caught by a snapshot-driven wait (see the equivalent race
// documented in tnf_kubelet_disruption.go).
//
// The observer's own polls go through the kube-apiserver, which can itself be
// briefly unreachable while a 2-node etcd loses majority during recovery (e.g.
// "could not get a etcd client", 503s). That creates a second, correlated blind
// spot: a poll can fail with an error during exactly the window the condition
// would have been True. Errors are counted and logged (not silently dropped) so
// callers can tell an unobservable window apart from a genuine absence of the
// condition.
type pacemakerDegradedObserver struct {
	oc       *exutil.CLI
	interval time.Duration

	mu       sync.Mutex
	observed bool
	message  string
	errCount int
	lastErr  error
	stopCh   chan struct{}
	stopOnce sync.Once
}

func newPacemakerDegradedObserver(oc *exutil.CLI, interval time.Duration) *pacemakerDegradedObserver {
	return &pacemakerDegradedObserver{oc: oc, interval: interval, stopCh: make(chan struct{})}
}

func (p *pacemakerDegradedObserver) Start() {
	go func() {
		for {
			select {
			case <-p.stopCh:
				return
			default:
				degraded, msg, err := apis.IsPacemakerHealthCheckDegraded(p.oc)
				p.mu.Lock()
				switch {
				case err != nil:
					p.errCount++
					p.lastErr = err
					framework.Logf("pacemakerDegradedObserver: poll error (will retry): %v", err)
				case degraded:
					if !p.observed {
						framework.Logf("pacemakerDegradedObserver: detected PacemakerHealthCheckDegraded=True (message: %q)", msg)
					}
					p.observed = true
					p.message = msg
				}
				p.mu.Unlock()
				time.Sleep(p.interval)
			}
		}
	}()
}

func (p *pacemakerDegradedObserver) Stop() {
	p.stopOnce.Do(func() { close(p.stopCh) })
}

func (p *pacemakerDegradedObserver) WasObserved() (message string, observed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.message, p.observed
}

// Errors returns how many polls errored and the most recent error, so callers
// can distinguish "condition never went True" from "the apiserver was
// unavailable for part of the observation window."
func (p *pacemakerDegradedObserver) Errors() (count int, lastErr error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.errCount, p.lastErr
}

// logPacemakerDegradedObserved is a non-blocking, informational check that
// reports whether the background observer saw PacemakerHealthCheckDegraded=True
// during its observation window. It distinguishes three outcomes:
//   - Observed: the condition was True at some point (expected during recovery).
//   - Inconclusive: polls failed (API unavailable during the disruption window),
//     so the condition may have been True but we couldn't see it.
//   - Not observed: no errors and no True — the fault resolved faster than the
//     status-collector snapshot interval.
//
// This never fails the test — PacemakerHealthCheckDegraded detection latency is
// covered by dedicated tests in tnf_pacemaker_healthcheck.go.
func logPacemakerDegradedObserved(observer *pacemakerDegradedObserver, context string) {
	msg, observed := observer.WasObserved()
	errCount, lastErr := observer.Errors()
	switch {
	case observed:
		framework.Logf("[sig-etcd][PHCCheck] %s: PacemakerHealthCheckDegraded=True observed (message: %q)", context, msg)
	case errCount > 0:
		framework.Logf("[sig-etcd][PHCMiss] %s: PacemakerHealthCheckDegraded observation inconclusive — "+
			"%d poll errors during observation window (last: %v)", context, errCount, lastErr)
	default:
		framework.Logf("[sig-etcd][PHCMiss] %s: PacemakerHealthCheckDegraded=True was never observed "+
			"(fault may have resolved within a single status-collector snapshot gap)", context)
	}
}

var _ = g.Describe("[sig-etcd][apigroup:config.openshift.io][OCPFeatureGate:DualReplica][Suite:openshift/two-node][Serial][Disruptive] Two Node with Fencing etcd disruption", g.Label("Disruptive", "OCPFeatureGate:DualReplica", "Serial", "apigroup:config.openshift.io", "sig-etcd"), g.Serial, func() {
	defer g.GinkgoRecover()

	var (
		oc                = exutil.NewCLIWithoutNamespace("").AsAdmin()
		etcdClientFactory *helpers.EtcdClientFactoryImpl
		execNode          corev1.Node
		targetNode        corev1.Node
		nodes             []corev1.Node
	)

	g.BeforeEach(func() {
		utils.SkipIfNotTopology(oc, v1.DualReplicaTopologyMode)

		etcdClientFactory = helpers.NewEtcdClientFactory(oc.KubeClient())

		// Health check fetches nodes internally and validates node count
		utils.SkipIfClusterIsNotHealthy(oc, etcdClientFactory)

		nodeList, err := utils.GetNodes(oc, utils.AllNodes)
		o.Expect(err).To(o.BeNil(), "Expected to retrieve nodes without error")
		o.Expect(len(nodeList.Items)).To(o.Equal(2), "Expected exactly 2 nodes for two-node cluster")

		randomIndex := rand.Intn(len(nodeList.Items))
		execNode = nodeList.Items[randomIndex]
		targetNode = nodeList.Items[(randomIndex+1)%len(nodeList.Items)]
		nodes = nodeList.Items

		// Log concise pcs and etcd status after every test (pass or fail) via SSH.
		g.DeferCleanup(func() {
			logFinalClusterStatus(nodes)
		})
	})

	g.AfterEach(func() {
		nodeList, err := utils.GetNodes(oc, utils.AllNodes)
		if err != nil || len(nodeList.Items) == 0 {
			framework.Logf("Warning: Could not retrieve nodes during cleanup: %v", err)
			return
		}
		cleanupNode := nodeList.Items[0]

		g.By("Cleanup: Ensuring maintenance mode is off")
		if _, err := exutil.DebugNodeRetryWithOptionsAndChroot(
			oc, cleanupNode.Name, "default", "bash", "-c",
			"sudo pcs property set maintenance-mode=false 2>/dev/null; true"); err != nil {
			framework.Logf("Warning: Failed to disable maintenance mode: %v", err)
		}

		g.By("Cleanup: Ensuring all nodes are out of per-node maintenance")
		for _, node := range nodeList.Items {
			if _, err := exutil.DebugNodeRetryWithOptionsAndChroot(
				oc, cleanupNode.Name, "default", "bash", "-c",
				fmt.Sprintf("sudo pcs node unmaintenance %s 2>/dev/null; true", node.Name)); err != nil {
				framework.Logf("Warning: Failed to unmaintenance %s: %v", node.Name, err)
			}
		}

		g.By("Cleanup: Ensuring all nodes are unstandby")
		for _, node := range nodeList.Items {
			if _, err := exutil.DebugNodeRetryWithOptionsAndChroot(
				oc, cleanupNode.Name, "default", "bash", "-c",
				fmt.Sprintf("sudo pcs node unstandby %s 2>/dev/null; true", node.Name)); err != nil {
				framework.Logf("Warning: Failed to unstandby %s: %v", node.Name, err)
			}
		}

		g.By("Cleanup: Ensuring etcd-clone is enabled")
		if err := services.PcsEnableResourceViaDebug(oc, cleanupNode.Name, etcdCloneResource); err != nil {
			framework.Logf("Warning: Failed to enable etcd-clone during cleanup: %v", err)
		}

		g.By("Cleanup: Clearing any stale learner_node CRM attribute")
		services.CrmDeleteAttributeViaDebug(oc, cleanupNode.Name, crmAttributeName)

		g.By("Cleanup: Clearing any stale force_new_cluster transient attributes")
		for _, node := range nodeList.Items {
			services.CrmDeleteTransientAttributeViaDebug(oc, cleanupNode.Name, node.Name, "force_new_cluster")
		}

		g.By("Cleanup: Ensuring no migration-threshold=INFINITY override remains")
		if current, err := getMigrationThreshold(oc, cleanupNode.Name); err == nil && current == "INFINITY" {
			framework.Logf("Warning: migration-threshold=INFINITY leaked past DeferCleanup, restoring default")
			restoreMigrationThreshold(oc, cleanupNode.Name, "")
		}

		g.By("Cleanup: Running pcs resource cleanup to clear failed actions")
		if output, err := exutil.DebugNodeRetryWithOptionsAndChroot(
			oc, cleanupNode.Name, "default", "bash", "-c", "sudo pcs resource cleanup"); err != nil {
			framework.Logf("Warning: Failed to run pcs resource cleanup during AfterEach: %v", err)
		} else {
			framework.Logf("PCS resource cleanup output: %s", output)
		}

		g.By("Cleanup: Validating cluster health (nodes ready, operators available)")
		o.Expect(utils.IsClusterHealthyWithTimeout(oc, longRecoveryTimeout)).Should(
			o.Succeed(), "Cluster must be healthy after cleanup")

		g.By("Cleanup: Validating etcd cluster health")
		o.Eventually(func() error {
			return utils.LogEtcdClusterStatus(oc, "AfterEach cleanup", etcdClientFactory)
		}, longRecoveryTimeout, utils.FiveSecondPollInterval).Should(
			o.Succeed(), "Etcd cluster must be healthy after cleanup")
	})

	// This test verifies that the resource agent's stop and start actions both clear
	// a stale learner_node CRM attribute. A stale attribute would prevent a node from
	// completing its etcd rejoin because the start action polls this attribute.
	g.It("should clean up stale learner_node attribute during etcd-clone stop and start operations", func() {
		g.By("Running inject + disable/enable cycle to verify learner_node cleanup on stop and start")
		result, _ := runDisableEnableCycle(oc, execNode.Name)

		// Verify the disable/enable completed successfully
		o.Expect(result.RawOutput).NotTo(o.ContainSubstring("DISABLE_FAILED"),
			"pcs resource disable should succeed")
		o.Expect(result.RawOutput).NotTo(o.ContainSubstring("ENABLE_FAILED"),
			"pcs resource enable should succeed")

		// Verify: attribute was cleared by the resource agent's stop action
		g.By("Verifying learner_node attribute was cleared after etcd-clone stop")
		o.Expect(result.StopQueryRC).NotTo(o.BeEmpty(),
			fmt.Sprintf("Expected STOP_RC in script output, raw output:\n%s", result.RawOutput))
		o.Expect(isAttributeCleared(result.StopQueryRC, result.StopQueryResult)).To(o.BeTrue(),
			fmt.Sprintf("Expected learner_node to be cleared after stop (RC=%s, result=%s)",
				result.StopQueryRC, result.StopQueryResult))
		framework.Logf("STOP path verified: learner_node was cleared by the resource agent stop action")

		g.By("Verifying learner_node attribute was cleared after etcd-clone start")
		o.Expect(result.StartQueryRC).NotTo(o.BeEmpty(),
			fmt.Sprintf("Expected START_RC in script output, raw output:\n%s", result.RawOutput))
		o.Expect(isAttributeCleared(result.StartQueryRC, result.StartQueryResult)).To(o.BeTrue(),
			fmt.Sprintf("Expected learner_node to be cleared after start (RC=%s, result=%s)",
				result.StartQueryRC, result.StartQueryResult))
		framework.Logf("START path verified: learner_node was cleared by the resource agent start action")

		g.By("Verifying pcs status shows etcd-clone Started on both nodes")
		o.Eventually(func() error {
			return verifyEtcdCloneStartedOnAllNodes(oc, execNode.Name, nodes)
		}, etcdResourceRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "etcd-clone should be Started on both nodes after disable/enable cycle")
	})

	// This test verifies that get_truly_active_resources_count() in the podman-etcd resource agent
	// correctly differentiates truly active resources from those being stopped.
	//
	// A disable/enable cycle triggers this code path because both instances restart cleanly
	// without force-new-cluster being pre-set, entering the branch that calls the function
	// and logs the active resource count.
	g.It("should exclude stopping resources from active count during etcd-clone disable/enable cycle", func() {
		logBaselines := services.PcsLogBaselinesViaDebug(oc, nodes)

		g.By("Running etcd-clone disable/enable cycle to trigger active resource count logic")
		runSimpleDisableEnableCycle(oc, execNode.Name)

		g.By("Waiting for etcd cluster to recover after disable/enable cycle")
		o.Eventually(func() error {
			return utils.LogEtcdClusterStatus(oc, "after disable/enable cycle", etcdClientFactory)
		}, etcdResourceRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "etcd cluster should recover after disable/enable cycle")

		g.By("Checking pacemaker logs for correct active resource count logic")
		expectPacemakerLogFound(oc, nodes, activeCountLogPattern, "Active count log entries", logBaselines)

		g.By("Verifying no 'Unexpected active resource count' errors in pacemaker logs")
		for _, node := range nodes {
			errorOutput, logErr := services.PcsLogGrepViaDebug(oc, node.Name, unexpectedCountError, logBaselines[node.Name])
			o.Expect(logErr).To(o.BeNil(),
				fmt.Sprintf("Expected to read pacemaker log on %s", node.Name))
			o.Expect(strings.TrimSpace(errorOutput)).To(o.BeEmpty(),
				fmt.Sprintf("Expected no 'Unexpected active resource count' errors on %s", node.Name))
		}

		g.By("Verifying pcs status shows etcd-clone Started on both nodes")
		o.Eventually(func() error {
			return verifyEtcdCloneStartedOnAllNodes(oc, execNode.Name, nodes)
		}, etcdResourceRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "etcd-clone should be Started on both nodes after disable/enable cycle")
	})

	// This test verifies that podman-etcd prevents simultaneous etcd member removal
	// when both nodes receive a graceful shutdown request.
	//
	// When etcd-clone is disabled, both nodes stop concurrently. The leave_etcd_member_list()
	// function detects this by counting the stopping resources. The alphabetically second node
	// is delayed by DELAY_SECOND_NODE_LEAVE_SEC (10s) to prevent WAL corruption.
	g.It("should delay the second node stop to prevent simultaneous etcd member removal", func() {
		// Capture per-node baseline log line counts before the disruptive action so
		// log assertions only consider lines emitted during this test.
		logBaselines := services.PcsLogBaselinesViaDebug(oc, nodes)

		g.By("Running etcd-clone disable/enable cycle to trigger simultaneous stop logic")
		runSimpleDisableEnableCycle(oc, execNode.Name)

		g.By("Waiting for etcd cluster to recover after disable/enable cycle")
		o.Eventually(func() error {
			return utils.LogEtcdClusterStatus(oc, "after disable/enable cycle", etcdClientFactory)
		}, etcdResourceRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "etcd cluster should recover after disable/enable cycle")

		g.By("Checking pacemaker logs for stopping resource count detection")
		expectPacemakerLogFound(oc, nodes, stoppingResourcesLogPattern, "Stopping resources log entries", logBaselines)

		g.By("Verifying delay intervention was applied on the alphabetically second node")
		sortedNames := []string{nodes[0].Name, nodes[1].Name}
		sort.Strings(sortedNames)
		secondNodeName := sortedNames[1]
		var secondNode corev1.Node
		for _, n := range nodes {
			if n.Name == secondNodeName {
				secondNode = n
				break
			}
		}
		delayOutput, delayErr := services.PcsLogGrepViaDebug(oc, secondNode.Name, delayStopLogPattern, logBaselines[secondNode.Name])
		o.Expect(delayErr).To(o.BeNil(),
			fmt.Sprintf("Expected to read pacemaker log on %s", secondNode.Name))
		o.Expect(strings.TrimSpace(delayOutput)).NotTo(o.BeEmpty(),
			fmt.Sprintf("Expected delay log on alphabetically second node %s", secondNode.Name))
		framework.Logf("Delay intervention confirmed on %s:\n%s", secondNode.Name, delayOutput)

		g.By("Verifying pcs status shows etcd-clone Started on both nodes")
		o.Eventually(func() error {
			return verifyEtcdCloneStartedOnAllNodes(oc, execNode.Name, nodes)
		}, etcdResourceRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "etcd-clone should be Started on both nodes after disable/enable cycle")
	})

	// This test verifies that an abrupt termination of the etcd container triggers a
	// coordinated "Error occurred" monitor state on both nodes before the cluster
	// self-heals automatically.
	//
	// When a local etcd container is killed, the podman-etcd resource agent must
	// coordinate recovery with the peer node. The surviving node sets force_new_cluster
	// and the killed node's etcd restarts and joins as a learner. During this process,
	// both nodes briefly enter a coordinated failed state visible in pcs status as
	// "Failed Resource Actions".
	//
	// The killed node's start action can transiently fail while waiting for the peer's
	// force_new_cluster coordination. To prevent Pacemaker from giving up on the
	// resource (migration-threshold), we raise it to INFINITY for this test so recovery
	// is purely automatic — the test never intervenes.
	g.It("should coordinate recovery with peer when local etcd container is killed [Requires:HypervisorSSHConfig]", func() {
		utils.SkipIfPacemakerHealthCheckBaselineNotReady(oc)

		originalThreshold, err := getMigrationThreshold(oc, execNode.Name)
		o.Expect(err).NotTo(o.HaveOccurred(), "Must read existing migration-threshold before mutating it")
		o.Expect(setMigrationThreshold(oc, execNode.Name, "INFINITY")).To(
			o.Succeed(), "Must raise migration-threshold before container kill")
		g.DeferCleanup(func() {
			restoreMigrationThreshold(oc, execNode.Name, originalThreshold)
		})

		g.By("Starting background PacemakerHealthCheckDegraded observer")
		degradedObserver := newPacemakerDegradedObserver(oc, 5*time.Second)
		degradedObserver.Start()
		defer degradedObserver.Stop()

		g.By(fmt.Sprintf("Killing etcd container on %s via SSH", targetNode.Name))
		killEtcdViaSSH(&targetNode)

		// Wait for the cluster to self-heal.
		g.By("Waiting for etcd cluster to self-heal after container kill")
		o.Eventually(func() error {
			return utils.LogEtcdClusterStatus(oc, "after container kill", etcdClientFactory)
		}, longRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "etcd cluster should self-heal after container kill")

		g.By("Checking whether PacemakerHealthCheckDegraded was observed during container kill/recovery (informational)")
		logPacemakerDegradedObserved(degradedObserver, "etcd container kill recovery")

		g.By("Verifying pcs status shows etcd-clone Started on both nodes")
		o.Eventually(func() error {
			return verifyEtcdCloneStartedOnAllNodes(oc, execNode.Name, nodes)
		}, longRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "etcd-clone should be Started on both nodes after recovery")

		// Verify that the coordinated failure was observed. We only check that
		// etcd appears in Failed Resource Actions — recovery success (both nodes
		// started, etcd healthy) is already verified above. Per-node assertions
		// are omitted because they depend on RA internals that may evolve.
		g.By("Checking pcs status for 'Failed Resource Actions' referencing etcd")
		pcsOutput, statusErr := exutil.DebugNodeRetryWithOptionsAndChroot(
			oc, execNode.Name, "default", "bash", "-c", "sudo pcs status")
		o.Expect(statusErr).To(o.BeNil(), "Expected to get pcs status without error")
		framework.Logf("PCS status after recovery:\n%s", pcsOutput)

		failedSection := services.ExtractPcsFailedActions(pcsOutput)
		o.Expect(failedSection).NotTo(o.BeEmpty(),
			"Expected pcs status to contain 'Failed Resource Actions' section after container kill")
		o.Expect(failedSection).To(o.ContainSubstring("etcd"),
			"Expected Failed Resource Actions to reference etcd")
		framework.Logf("Failed Resource Actions section:\n%s", failedSection)

		g.By("Waiting for PacemakerHealthCheckDegraded to clear after coordinated recovery")
		o.Expect(apis.WaitForPacemakerHealthCheckCleared(oc, longRecoveryTimeout)).
			ShouldNot(o.HaveOccurred(), "PacemakerHealthCheckDegraded should clear after coordinated recovery")
	})

	// This test verifies that Pacemaker detects an etcd process crash and automatically
	// restarts it, resulting in both nodes becoming healthy voting members.
	g.It("should recover from etcd process crash [Requires:HypervisorSSHConfig]", func() {
		utils.SkipIfPacemakerHealthCheckBaselineNotReady(oc)

		originalThreshold, err := getMigrationThreshold(oc, execNode.Name)
		o.Expect(err).NotTo(o.HaveOccurred(), "Must read existing migration-threshold before mutating it")
		o.Expect(setMigrationThreshold(oc, execNode.Name, "INFINITY")).To(
			o.Succeed(), "Must raise migration-threshold before killing etcd")
		g.DeferCleanup(func() {
			restoreMigrationThreshold(oc, execNode.Name, originalThreshold)
		})

		g.By("Starting background PacemakerHealthCheckDegraded observer")
		degradedObserver := newPacemakerDegradedObserver(oc, 5*time.Second)
		degradedObserver.Start()
		defer degradedObserver.Stop()

		g.By(fmt.Sprintf("Killing etcd process/container on %s via SSH", targetNode.Name))
		killEtcdViaSSH(&targetNode)

		g.By("Waiting for cluster to recover - both nodes become started voting members")
		validateEtcdRecoveryState(oc, etcdClientFactory,
			&execNode,
			&targetNode, true, false,
			6*time.Minute, 45*time.Second)

		g.By("Checking whether PacemakerHealthCheckDegraded was observed during process crash/recovery (informational)")
		logPacemakerDegradedObserved(degradedObserver, "etcd process crash recovery")

		g.By("Waiting for PacemakerHealthCheckDegraded to clear after etcd process crash recovery")
		o.Expect(apis.WaitForPacemakerHealthCheckCleared(oc, 6*time.Minute)).
			ShouldNot(o.HaveOccurred(), "PacemakerHealthCheckDegraded should clear after etcd process crash recovery")
	})

	// This test verifies that the podman-etcd resource agent retries setting
	// CRM attributes when they fail during the force-new-cluster recovery path.
	//
	// When the learner_node CIB attribute is deleted while a node is in standby,
	// the returning node's start action polls for the attribute but finds it missing.
	// Without the retry fix, the node gets stuck in the LEARNER=true stage because
	// nobody re-sets the attribute. With the fix, the leader node's monitor detects
	// that a learner member exists in etcd but the learner_node attribute is missing,
	// and retries setting it, allowing the returning node to proceed.
	//
	// Test flow:
	// 1. Put a node in standby (triggers force-new-cluster on the peer)
	// 2. Wait for the standby node to appear as a learner in etcd member list
	// 3. Delete the learner_node CRM attribute
	// 4. Unstandby the node
	// 5. Verify both nodes recover to voting etcd members
	g.It("should retry setting learner_node attribute after deletion during force-new-cluster recovery", func() {
		utils.SkipIfPacemakerHealthCheckBaselineNotReady(oc)
		// Gate before standby: the degraded wait below accepts any reason, so a collector
		// already stalled before the disruption would let this pass on unrelated stale status.

		standbyNode := targetNode

		// Put the standby node in standby mode.
		g.By(fmt.Sprintf("Putting %s in standby", standbyNode.Name))
		output, err := exutil.DebugNodeRetryWithOptionsAndChroot(
			oc, execNode.Name, "default", "bash", "-c",
			fmt.Sprintf("sudo pcs node standby %s", standbyNode.Name))
		o.Expect(err).To(o.BeNil(),
			fmt.Sprintf("Expected pcs node standby to succeed, output: %s", output))
		framework.Logf("PCS node standby output: %s", output)

		g.By("Waiting for PacemakerHealthCheckDegraded=True after node standby")
		o.Expect(apis.WaitForPacemakerHealthCheckDegraded(oc, "", apis.PacemakerDegradedDetectionTimeout)).
			ShouldNot(o.HaveOccurred(), "PacemakerHealthCheckDegraded should become True after node standby")

		// Wait for force-new-cluster recovery to complete.
		g.By(fmt.Sprintf("Waiting for %s to appear as learner in etcd member list", standbyNode.Name))
		o.Eventually(func() error {
			members, err := utils.GetMembers(etcdClientFactory)
			if err != nil {
				return fmt.Errorf("failed to get etcd members: %v", err)
			}
			_, isLearner, err := utils.GetMemberState(&standbyNode, members)
			if err != nil {
				return fmt.Errorf("standby node not in member list yet: %v", err)
			}
			if !isLearner {
				return fmt.Errorf("standby node %s is not a learner yet", standbyNode.Name)
			}
			framework.Logf("Standby node %s confirmed as learner in etcd member list", standbyNode.Name)
			return nil
		}, longRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "Standby node should appear as learner in etcd member list")

		g.By("Logging pcs status after standby")
		if pcsOutput, pcsErr := exutil.DebugNodeRetryWithOptionsAndChroot(
			oc, execNode.Name, "default", "bash", "-c", "sudo pcs status"); pcsErr == nil {
			framework.Logf("PCS status after standby:\n%s", pcsOutput)
		}

		// Verify learner_node attribute is set before we delete it.
		// The attribute is set by the leader's monitor action which runs asynchronously
		// after detecting the learner, so poll until it appears.
		g.By("Verifying learner_node CRM attribute is set")
		var attrOutput string
		o.Eventually(func() error {
			var queryErr error
			attrOutput, queryErr = services.CrmQueryAttributeViaDebug(oc, execNode.Name, crmAttributeName)
			return queryErr
		}, etcdResourceRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "Expected learner_node attribute to exist after force-new-cluster recovery")
		framework.Logf("learner_node attribute value: %s", attrOutput)

		// Delete the learner_node attribute and immediately verify deletion in a single
		// debug pod to avoid a race with the monitor action that re-sets it every 30s.
		g.By("Deleting learner_node CRM attribute and verifying deletion")
		deleteAndVerifyScript := fmt.Sprintf(
			`sudo crm_attribute --name %[1]s --delete 2>/dev/null
			VERIFY_RESULT=$(sudo crm_attribute --query --name %[1]s 2>&1); VERIFY_RC=$?
			echo "VERIFY_RC=${VERIFY_RC}"
			echo "VERIFY_RESULT=${VERIFY_RESULT}"`, crmAttributeName)
		deleteOutput, _ := exutil.DebugNodeRetryWithOptionsAndChroot(
			oc, execNode.Name, "default", "bash", "-c", deleteAndVerifyScript)
		framework.Logf("Delete and verify output:\n%s", deleteOutput)

		verifyRC := extractValue(deleteOutput, "VERIFY_RC=")
		verifyResult := extractValue(deleteOutput, "VERIFY_RESULT=")
		o.Expect(isAttributeCleared(verifyRC, verifyResult)).To(o.BeTrue(),
			fmt.Sprintf("Expected learner_node to be cleared after deletion (RC=%s, result=%s)",
				verifyRC, verifyResult))

		// Unstandby the node. With the retry fix, the leader node's monitor detects
		// the missing attribute and re-sets it, allowing the returning node to proceed.
		g.By(fmt.Sprintf("Unstandby %s to trigger etcd rejoin", standbyNode.Name))
		output, err = exutil.DebugNodeRetryWithOptionsAndChroot(
			oc, execNode.Name, "default", "bash", "-c",
			fmt.Sprintf("sudo pcs node unstandby %s", standbyNode.Name))
		o.Expect(err).To(o.BeNil(),
			fmt.Sprintf("Expected pcs node unstandby to succeed, output: %s", output))
		framework.Logf("PCS node unstandby output: %s", output)

		// Wait for both nodes to become voting etcd members.
		g.By("Waiting for both nodes to become voting etcd members")
		o.Eventually(func() error {
			members, err := utils.GetMembers(etcdClientFactory)
			if err != nil {
				return fmt.Errorf("failed to get etcd members: %v", err)
			}
			if len(members) != 2 {
				return fmt.Errorf("expected 2 members, found %d", len(members))
			}
			for i := range nodes {
				isStarted, isLearner, err := utils.GetMemberState(&nodes[i], members)
				if err != nil {
					return fmt.Errorf("member %s not found: %v", nodes[i].Name, err)
				}
				if !isStarted {
					return fmt.Errorf("member %s is not started", nodes[i].Name)
				}
				if isLearner {
					return fmt.Errorf("member %s is still a learner", nodes[i].Name)
				}
			}
			framework.Logf("Both etcd members are now voting members")
			return nil
		}, longRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "Both nodes should become voting etcd members")

		g.By("Verifying pcs status shows etcd-clone Started on both nodes")
		o.Eventually(func() error {
			return verifyEtcdCloneStartedOnAllNodes(oc, execNode.Name, nodes)
		}, longRecoveryTimeout, utils.FiveSecondPollInterval).ShouldNot(
			o.HaveOccurred(), "etcd-clone should be Started on both nodes after recovery")

		g.By("Waiting for PacemakerHealthCheckDegraded to clear after attribute retry recovery")
		o.Expect(apis.WaitForPacemakerHealthCheckCleared(oc, longRecoveryTimeout)).
			ShouldNot(o.HaveOccurred(), "PacemakerHealthCheckDegraded should clear after attribute retry recovery")
	})
})
