package ginkgo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const nodeResourceLabelKey = "noderesource.test.openshift.io/name"

// nodeResourceSuiteName is the only suite that uses the NodeResource bucket
// and dedicated pool. Other suites may carry NodeResource labels on individual
// tests without triggering pool provisioning (see cmd_runsuite.go).
const nodeResourceSuiteName = "openshift/nodes/isolated"

// nodeResourceNoProgressDeadline is the idle stall limit when no test holds
// pool nodes. Must exceed the longest test (suite timeout 40m). In-flight
// tests holding reserved nodes do not count toward this deadline.
const nodeResourceNoProgressDeadline = 45 * time.Minute

// nodeResourceUnlabelTimeout bounds API waits when removing reservation labels.
const nodeResourceUnlabelTimeout = 2 * time.Minute

// nodeResourceUnlabelRetries is MarkTestComplete unlabel attempts before quarantine.
const nodeResourceUnlabelRetries = 3

// NodeResource label constants used by g.Label() in test files and by the scheduler.
const (
	NodeResourceLabel          = "NodeResource"
	NodeResourceNumNodesPrefix = "NodeResourceNumNodes="
	NodeResourceNamePrefix     = "NodeResourceName="
	// NodeResourceMCPLabel serializes tests that change worker MCP membership or configuration.
	NodeResourceMCPLabel = "NodeResourceMCP"
)

type nodeResourceConfig struct {
	numNodes int
	label    string
	isAll    bool
	mcp      bool
}

// parseNodeResourceFromSpec extracts NodeResource config from test.spec.Labels.
// Tests declare requirements via g.Label("NodeResource", "NodeResourceNumNodes=1", "NodeResourceName=foo").
// When multiple NodeResourceNumNodes= labels exist (e.g. inherited from a parent
// container plus an override on the It), the largest value wins.
func parseNodeResourceFromSpec(test *testCase) (*nodeResourceConfig, error) {
	if test.spec == nil || test.spec.ExtensionTestSpec == nil {
		return nil, fmt.Errorf("test %q has no spec/labels", test.name)
	}
	labels := test.spec.ExtensionTestSpec.Labels
	if !labels.Has(NodeResourceLabel) {
		return nil, fmt.Errorf("test %q missing %s label", test.name, NodeResourceLabel)
	}

	cfg := &nodeResourceConfig{}
	for _, l := range labels.UnsortedList() {
		if strings.HasPrefix(l, NodeResourceNumNodesPrefix) {
			val := strings.TrimPrefix(l, NodeResourceNumNodesPrefix)
			if val == "all" {
				cfg.isAll = true
				cfg.numNodes = -1
			} else {
				n, err := strconv.Atoi(val)
				if err != nil {
					return nil, fmt.Errorf("invalid NodeResourceNumNodes %q in test %q: %w", val, test.name, err)
				}
				if n <= 0 {
					return nil, fmt.Errorf("NodeResourceNumNodes must be positive or 'all', got %q in test %q", val, test.name)
				}
				// When an It overrides a parent Describe's numNodes, both
				// labels are present; take the larger (more demanding) value.
				if n > cfg.numNodes {
					cfg.numNodes = n
				}
			}
		}
		if strings.HasPrefix(l, NodeResourceNamePrefix) {
			cfg.label = strings.TrimPrefix(l, NodeResourceNamePrefix)
		}
		if l == NodeResourceMCPLabel {
			cfg.mcp = true
		}
	}
	if cfg.label == "" {
		return nil, fmt.Errorf("test %q has NodeResource label but missing NodeResourceName=", test.name)
	}
	if cfg.numNodes == 0 && !cfg.isAll {
		cfg.numNodes = 1 // default to 1 node if not specified
	}
	return cfg, nil
}

type nodeResourceScheduler struct {
	mu          sync.Mutex
	cond        *sync.Cond
	kubeClient  kubernetes.Interface
	workerNodes []string
	reservedBy  map[string]string // in-flight test only (node -> NodeResourceName)
	mcpInFlight bool              // serialize tests that change worker MCP membership/config
	quarantined map[string]string // stale label, not schedulable; does not block stall detection
	tests       []*testCase
	configs     map[string]*nodeResourceConfig
	// lastProgress is updated every time a test is successfully dispatched
	// or completes, and is used to detect a scheduler that has stalled with
	// no forward progress (see nodeResourceNoProgressDeadline).
	lastProgress time.Time
}

// newNodeResourceScheduler schedules [NodeResource] tests onto workerNames
// (typically nodes selected by createNodeResourcePool).
func newNodeResourceScheduler(ctx context.Context, kubeClient kubernetes.Interface, tests []*testCase, workerNames []string) (*nodeResourceScheduler, error) {
	if len(workerNames) == 0 {
		return nil, fmt.Errorf("no worker nodes available for NodeResource tests")
	}
	workerNames = append([]string(nil), workerNames...)
	sort.Strings(workerNames)

	configs := make(map[string]*nodeResourceConfig, len(tests))
	var schedulable, skipped []*testCase
	for _, t := range tests {
		cfg, err := parseNodeResourceFromSpec(t)
		if err != nil {
			return nil, err
		}
		needed := cfg.numNodes
		if cfg.isAll {
			needed = len(workerNames)
		}
		if needed > len(workerNames) {
			logrus.Warnf("Skipping test %q: requires %d nodes but only %d available", t.name, needed, len(workerNames))
			skipped = append(skipped, t)
			continue
		}
		configs[t.name] = cfg
		schedulable = append(schedulable, t)
	}
	if len(skipped) > 0 {
		markTestsSkipped(skipped, fmt.Sprintf("requires more nodes than available (%d)", len(workerNames)))
	}
	if len(schedulable) == 0 {
		return nil, fmt.Errorf("no tests are schedulable with %d available worker node(s)", len(workerNames))
	}
	tests = schedulable

	staleErrs := make([]error, len(workerNames))
	var staleWg sync.WaitGroup
	for i, nodeName := range workerNames {
		staleWg.Add(1)
		go func(idx int, name string) {
			defer staleWg.Done()
			node, err := kubeClient.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				staleErrs[idx] = fmt.Errorf("failed to get node %s: %w", name, err)
				return
			}
			if _, hasLabel := node.Labels[nodeResourceLabelKey]; hasLabel {
				logrus.Warnf("Removing stale %s label from node %s", nodeResourceLabelKey, name)
				if err := unlabelNode(ctx, kubeClient, name); err != nil {
					staleErrs[idx] = fmt.Errorf("failed to remove stale label from node %s: %w", name, err)
				}
			}
		}(i, nodeName)
	}
	staleWg.Wait()
	for _, err := range staleErrs {
		if err != nil {
			return nil, err
		}
	}

	// Copy the test pointer slice so queue removal does not corrupt the
	// caller's backing array (cmd_runsuite.go retains the original slice
	// for result reporting).
	queue := make([]*testCase, len(tests))
	copy(queue, tests)

	nrs := &nodeResourceScheduler{
		kubeClient:   kubeClient,
		workerNodes:  workerNames,
		reservedBy:   make(map[string]string),
		quarantined:  make(map[string]string),
		tests:        queue,
		configs:      configs,
		lastProgress: time.Now(),
	}
	nrs.cond = sync.NewCond(&nrs.mu)

	logrus.Infof("NodeResource scheduler initialized: %d tests, %d worker nodes available", len(tests), len(workerNames))
	return nrs, nil
}

func (nrs *nodeResourceScheduler) GetNextTestToRun(ctx context.Context) *testCase {
	nrs.mu.Lock()
	defer nrs.mu.Unlock()

	for {
		if ctx.Err() != nil {
			return nil
		}
		if len(nrs.tests) == 0 {
			return nil
		}

		freeNodes := nrs.getReadyFreeNodesLocked(ctx)

		for i := 0; i < len(nrs.tests); i++ {
			test := nrs.tests[i]
			cfg := nrs.configs[test.name]

			if cfg.mcp && nrs.mcpInFlight {
				continue
			}

			// Skip if this label is already reserved by a running test
			if nrs.isLabelReservedLocked(cfg.label) {
				continue
			}

			needed := cfg.numNodes
			if cfg.isAll {
				needed = len(nrs.workerNodes)
				if len(freeNodes) != len(nrs.workerNodes) {
					continue
				}
			}

			if len(freeNodes) < needed {
				continue
			}

			reserved := freeNodes[:needed]

			if err, stillLabeled := labelNodes(ctx, nrs.kubeClient, reserved, cfg.label); err != nil {
				logrus.Errorf("Failed to label nodes for test %s: %v, marking test failed", test.name, err)
				now := time.Now()
				test.start = now
				test.end = now
				test.failed = true
				test.success = false
				test.skipped = false
				test.testOutputBytes = []byte(fmt.Sprintf("NodeResource scheduler failed to label nodes: %v", err))
				for _, nodeName := range stillLabeled {
					logrus.Errorf("Quarantining node %s after failed label rollback (label %q, test %s)", nodeName, cfg.label, test.name)
					nrs.quarantined[nodeName] = cfg.label
				}
				nrs.tests = append(nrs.tests[:i], nrs.tests[i+1:]...)
				nrs.lastProgress = now
				// Restart scan: removal shifted indices.
				i = -1
				continue
			}

			for _, nodeName := range reserved {
				nrs.reservedBy[nodeName] = cfg.label
			}
			if cfg.mcp {
				nrs.mcpInFlight = true
			}

			nrs.tests = append(nrs.tests[:i], nrs.tests[i+1:]...)
			nrs.lastProgress = time.Now()
			return test
		}

		// Tests holding pool nodes are in flight; waiting is expected.
		if len(nrs.reservedBy) > 0 {
			nrs.cond.Wait()
			continue
		}

		if stalled := time.Since(nrs.lastProgress); stalled > nodeResourceNoProgressDeadline {
			logrus.Errorf("NodeResource scheduler made no progress for %s with no tests in flight; failing remaining %d test(s) instead of hanging the suite", stalled.Round(time.Second), len(nrs.tests))
			markTestsFailed(nrs.tests, fmt.Sprintf(
				"NodeResource scheduler made no progress for %s while no test was running: no pool node became free/Ready to satisfy the next queued test (a node may be stuck NotReady). Failing remaining test(s) instead of hanging the suite.",
				stalled.Round(time.Second)))
			nrs.tests = nil
			nrs.cond.Broadcast()
			return nil
		}

		nrs.cond.Wait()
	}
}

func (nrs *nodeResourceScheduler) isLabelReservedLocked(label string) bool {
	for _, reservedLabel := range nrs.reservedBy {
		if reservedLabel == label {
			return true
		}
	}
	for _, quarantinedLabel := range nrs.quarantined {
		if quarantinedLabel == label {
			return true
		}
	}
	return false
}

// MarkTestComplete unlabels nodes; failed unlabel goes to quarantined, not reservedBy.
func (nrs *nodeResourceScheduler) MarkTestComplete(test *testCase) {
	cfg := nrs.configs[test.name]

	// Identify nodes reserved by this test.
	nrs.mu.Lock()
	var nodesToRelease []string
	for nodeName, reservedLabel := range nrs.reservedBy {
		if reservedLabel == cfg.label {
			nodesToRelease = append(nodesToRelease, nodeName)
		}
	}
	nrs.mu.Unlock()

	// Remove labels before freeing slots so a same-label test cannot acquire
	// a node that still carries the previous reservation's label.
	cleanupCtx, cancel := context.WithTimeout(context.Background(), nodeResourceUnlabelTimeout)
	defer cancel()

	quarantined := make(map[string]bool)
	for _, nodeName := range nodesToRelease {
		var err error
		for attempt := 1; attempt <= nodeResourceUnlabelRetries; attempt++ {
			if err = unlabelNodeIfStillReserved(cleanupCtx, nrs.kubeClient, nodeName, cfg.label); err == nil {
				break
			}
			logrus.Warnf("Attempt %d/%d: failed to remove NodeResource label from node %s after test %s: %v",
				attempt, nodeResourceUnlabelRetries, nodeName, test.name, err)
		}
		if err != nil {
			logrus.Errorf("Quarantining node %s after failed unlabel for test %s: %v", nodeName, test.name, err)
			quarantined[nodeName] = true
		}
	}

	nrs.mu.Lock()
	for _, nodeName := range nodesToRelease {
		delete(nrs.reservedBy, nodeName)
		if quarantined[nodeName] {
			nrs.quarantined[nodeName] = cfg.label
		}
	}
	if cfg.mcp {
		nrs.mcpInFlight = false
	}
	nrs.lastProgress = time.Now()
	nrs.cond.Broadcast()
	nrs.mu.Unlock()
}

func (nrs *nodeResourceScheduler) getFreeNodesLocked() []string {
	var free []string
	for _, name := range nrs.workerNodes {
		if _, reserved := nrs.reservedBy[name]; reserved {
			continue
		}
		if _, quarantined := nrs.quarantined[name]; quarantined {
			continue
		}
		free = append(free, name)
	}
	return free
}

func (nrs *nodeResourceScheduler) getReadyFreeNodesLocked(ctx context.Context) []string {
	free := nrs.getFreeNodesLocked()
	var ready []string
	for _, name := range free {
		checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		node, err := nrs.kubeClient.CoreV1().Nodes().Get(checkCtx, name, metav1.GetOptions{})
		cancel()
		if err != nil {
			logrus.Warnf("Failed to check readiness of node %s, skipping: %v", name, err)
			continue
		}
		if isNodeReady(node) {
			ready = append(ready, name)
		}
	}
	return ready
}

func isNodeReady(node *corev1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// labelNodes returns (err, nodesStillLabeled) when assignment or rollback leaves a stale label.
func labelNodes(ctx context.Context, kubeClient kubernetes.Interface, nodeNames []string, label string) (error, []string) {
	errs := make([]error, len(nodeNames))
	var wg sync.WaitGroup
	for i, nodeName := range nodeNames {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			patchData := []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, nodeResourceLabelKey, label))
			_, errs[idx] = kubeClient.CoreV1().Nodes().Patch(ctx, name, types.MergePatchType, patchData, metav1.PatchOptions{})
		}(i, nodeName)
	}
	wg.Wait()

	var firstErr error
	var successNodes []string
	for i, err := range errs {
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("failed to label node %s: %w", nodeNames[i], err)
		}
		if err == nil {
			successNodes = append(successNodes, nodeNames[i])
		}
	}
	if firstErr != nil {
		// Rollback ALL attempted nodes, not just successNodes: a PATCH that
		// returned an error may still have been applied by the server (e.g.
		// response lost on EOF/timeout). unlabelNode is idempotent — removing
		// a label that was never set is a harmless no-op.
		var mu sync.Mutex
		var stillLabeled []string
		var rollbackWg sync.WaitGroup
		for _, name := range nodeNames {
			rollbackWg.Add(1)
			go func(n string) {
				defer rollbackWg.Done()
				if rollbackErr := unlabelNode(ctx, kubeClient, n); rollbackErr != nil {
					logrus.Errorf("Failed to rollback label on node %s during cleanup: %v", n, rollbackErr)
					mu.Lock()
					stillLabeled = append(stillLabeled, n)
					mu.Unlock()
				}
			}(name)
		}
		rollbackWg.Wait()
		return firstErr, stillLabeled
	}
	return nil, nil
}

func unlabelNode(ctx context.Context, kubeClient kubernetes.Interface, nodeName string) error {
	patchData := []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:null}}}`, nodeResourceLabelKey))
	_, err := kubeClient.CoreV1().Nodes().Patch(ctx, nodeName, types.MergePatchType, patchData, metav1.PatchOptions{})
	return err
}

// unlabelNodeIfStillReserved removes the reservation label only when the node
// is still assigned to expectedLabel. Avoids clobbering a label set by a test
// that started after this one released the node from reservedBy.
func unlabelNodeIfStillReserved(ctx context.Context, kubeClient kubernetes.Interface, nodeName, expectedLabel string) error {
	node, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if node.Labels[nodeResourceLabelKey] != expectedLabel {
		return nil
	}
	return unlabelNode(ctx, kubeClient, nodeName)
}

func runNodeResourceSchedulerPhase(
	ctx context.Context,
	tests []*testCase,
	parallelism int,
	kubeClient kubernetes.Interface,
	poolNodeNames []string,
	commandContext *commandContext,
	testOutput testOutputConfig,
	maybeAbortOnFailureFn testAbortFunc,
) {
	if len(tests) == 0 {
		return
	}
	if parallelism < 1 {
		parallelism = 1
	}
	if parallelism > len(tests) {
		parallelism = len(tests)
	}

	scheduler, err := newNodeResourceScheduler(ctx, kubeClient, tests, poolNodeNames)
	if err != nil {
		logrus.Errorf("Failed to initialize NodeResource scheduler: %v", err)
		markTestsFailed(tests, fmt.Sprintf("NodeResource scheduler initialization failed: %v", err))
		return
	}

	testSuiteProgress := newTestSuiteProgress(len(tests))
	testSuiteRunner := &testSuiteRunnerImpl{
		commandContext:        commandContext,
		testOutput:            testOutput,
		testSuiteProgress:     testSuiteProgress,
		maybeAbortOnFailureFn: maybeAbortOnFailureFn,
	}

	logrus.Infof("Starting NodeResource scheduler: %d test(s), %d pool node(s), parallelism=%d",
		len(tests), len(poolNodeNames), parallelism)

	go func() {
		<-ctx.Done()
		scheduler.mu.Lock()
		scheduler.cond.Broadcast()
		scheduler.mu.Unlock()
	}()

	ticker := time.NewTicker(30 * time.Second)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				scheduler.cond.Broadcast()
			}
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < parallelism; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runTestsUntilDone(ctx, scheduler, testSuiteRunner)
		}()
	}
	wg.Wait()

	cleanupCtx, cancel := context.WithTimeout(context.Background(), nodeResourceUnlabelTimeout)
	defer cancel()
	scheduler.mu.Lock()
	var orphaned []string
	for nodeName := range scheduler.reservedBy {
		orphaned = append(orphaned, nodeName)
	}
	for nodeName := range scheduler.quarantined {
		orphaned = append(orphaned, nodeName)
	}
	scheduler.mu.Unlock()
	for _, nodeName := range orphaned {
		logrus.Warnf("Cleaning up orphaned/quarantined NodeResource label on node %s", nodeName)
		if err := unlabelNode(cleanupCtx, scheduler.kubeClient, nodeName); err != nil {
			logrus.Errorf("Failed to clean up orphaned/quarantined NodeResource label on node %s: %v", nodeName, err)
		}
	}
}

func executeNodeResourceTests(
	ctx context.Context,
	tests []*testCase,
	commandContext *commandContext,
	testOutput testOutputConfig,
	maybeAbortOnFailureFn testAbortFunc,
	restConfig *rest.Config,
) {
	if len(tests) == 0 {
		return
	}

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		logrus.Errorf("Failed to create kubernetes client for NodeResource tests: %v", err)
		markTestsFailed(tests, fmt.Sprintf("NodeResource scheduler initialization failed: %v", err))
		return
	}

	// Reuse existing workers for this bucket; clone a worker pool only when none
	// are available and the cluster can provision new nodes.
	pool, err := createNodeResourcePool(ctx, restConfig, kubeClient, nodeResourcePoolSize())
	if pool != nil {
		defer teardownNodeResourcePool(context.Background(), restConfig, pool)
	}
	if err != nil {
		if errors.Is(err, errNoUsableWorkers) {
			// e.g. Single Node OpenShift (no Machine API to clone from), or bare
			// metal where every host is already claimed by an existing Machine.
			logrus.Infof("Skipping %d NodeResource test(s): %v", len(tests), err)
			markTestsSkipped(tests, err.Error())
			return
		}
		logrus.Errorf("Failed to prepare NodeResource worker pool: %v", err)
		markTestsFailed(tests, fmt.Sprintf("Failed to prepare NodeResource worker pool: %v", err))
		return
	}

	parallelism := len(pool.nodeNames)
	logrus.Infof("NodeResource bucket: %d test(s) on %d pool node(s), parallelism=%d",
		len(tests), parallelism, parallelism)

	// Run on the pool with pool-wide parallelism. The scheduler prevents overlap
	// for same-name tests and serializes MCP-changing tests via NodeResourceMCP;
	// the global [Serial] convention is not used here.
	runNodeResourceSchedulerPhase(ctx, tests, parallelism, kubeClient, pool.nodeNames,
		commandContext, testOutput, maybeAbortOnFailureFn)
}

func isNodeResourceTest(test *testCase) bool {
	if test.spec != nil && test.spec.ExtensionTestSpec != nil {
		return test.spec.ExtensionTestSpec.Labels.Has(NodeResourceLabel)
	}
	return false
}

// markTestsFailed marks tests failed when pool or scheduler setup fails.
func markTestsFailed(tests []*testCase, reason string) {
	now := time.Now()
	for _, test := range tests {
		test.start = now
		test.end = now
		test.flake = false
		test.failed = true
		test.skipped = false
		test.success = false
		test.timedOut = false
		test.testOutputBytes = []byte(reason)
	}
}

// markTestsSkipped marks tests skipped when the pool cannot be provisioned.
func markTestsSkipped(tests []*testCase, reason string) {
	now := time.Now()
	for _, test := range tests {
		test.start = now
		test.end = now
		test.flake = false
		test.failed = false
		test.skipped = true
		test.success = false
		test.timedOut = false
		test.testOutputBytes = []byte(reason)
	}
}
