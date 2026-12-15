package ginkgo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/test/extensions"
	"github.com/openshift/origin/pkg/test/ginkgo/junitapi"
)

// ExecuteNative runs tests by handing each extension binary its whole set of tests in one native Ginkgo
// invocation (`run-native`), instead of one process per test. Ginkgo schedules the specs across its own
// long-lived worker processes, which gives Ordered containers with BeforeAll/AfterAll their real
// semantics. Tests marked [Serial] run afterwards, one binary at a time, with a single worker. Tests
// declaring isolation conflicts or taints keep the legacy scheduler, which is what enforces them.
//
// Results are recorded exactly as RunOneTest records them (log, monitor intervals, testCase state) so
// junit and everything downstream is unchanged. Binaries that predate run-native fall back to Execute.
func (q *parallelByFileTestQueue) ExecuteNative(ctx context.Context, tests []*testCase, parallelism int, testOutput testOutputConfig, maybeAbortOnFailureFn testAbortFunc, logDir string) {
	if ctx.Err() != nil || len(tests) == 0 {
		return
	}
	runner := &testSuiteRunnerImpl{
		commandContext:        q.commandContext,
		testOutput:            testOutput,
		testSuiteProgress:     newTestSuiteProgress(len(tests)),
		maybeAbortOnFailureFn: maybeAbortOnFailureFn,
	}

	var toRun []*testCase
	for _, t := range tests {
		if t.skipped || t.binary == nil {
			runner.RunOneTest(ctx, t) // records skip / misconfiguration exactly as before
			continue
		}
		toRun = append(toRun, t)
	}

	// probe binaries concurrently up front; results are cached
	var probes sync.WaitGroup
	for binary := range groupByBinary(toRun) {
		probes.Add(1)
		go func() {
			defer probes.Done()
			supportsNative(ctx, binary)
		}()
	}
	probes.Wait()
	isNative := func(t *testCase) bool { return supportsNative(ctx, t.binary) }
	serial, parallel := splitTests(toRun, isSerialTest)
	// Ginkgo workers know nothing about isolation. Tests declaring conflicts go through the shared
	// legacy scheduler, which enforces them, and tainted tests get a phase of their own so nothing
	// that doesn't tolerate them runs alongside.
	tainted, parallel := splitTests(parallel, hasIsolationTaint)
	parallel, legacy := splitTests(parallel, func(t *testCase) bool { return isNative(t) && !hasIsolationConflict(t) })
	serial, legacySerial := splitTests(serial, isNative)

	// Every native binary is one group with its own long-lived workers. Tests from binaries without
	// run-native share a single process-per-test pool, exactly like the legacy path.
	var groups []nativeGroup
	for binary, binTests := range groupByBinary(parallel) {
		groups = append(groups, nativeGroup{tests: binTests, run: func(procs int) {
			q.runNativeBinary(ctx, runner, binary, binTests, procs, logDir)
		}})
	}
	if len(legacy) > 0 {
		logrus.Infof("Running %d tests from binaries without run-native support one process per test", len(legacy))
		groups = append(groups, nativeGroup{tests: legacy, run: func(procs int) {
			execute(ctx, runner, legacy, procs)
		}})
	}
	runGroups(groups, parallelism)

	if len(tainted) > 0 {
		logrus.Infof("Running %d tests that declare isolation taints after the parallel phase", len(tainted))
		execute(ctx, runner, tainted, parallelism)
	}

	for binary, binTests := range groupByBinary(serial) {
		if ctx.Err() != nil {
			return
		}
		q.runNativeBinary(ctx, runner, binary, binTests, 1, logDir)
	}
	execute(ctx, runner, legacySerial, 1)
}

func hasIsolationConflict(t *testCase) bool {
	return t.spec != nil && len(t.spec.Resources.Isolation.Conflict) > 0
}

func hasIsolationTaint(t *testCase) bool {
	return t.spec != nil && len(t.spec.Resources.Isolation.Taint) > 0
}

var supportsNative = func(ctx context.Context, binary *extensions.TestBinary) bool {
	return binary.SupportsNative(ctx)
}

type nativeGroup struct {
	tests []*testCase
	run   func(procs int)
}

// runGroups runs the groups concurrently without the total number of worker processes ever exceeding
// parallelism. Larger groups start first; when there are more groups than slots the rest wait.
func runGroups(groups []nativeGroup, parallelism int) {
	parallelism = max(1, parallelism)
	sort.SliceStable(groups, func(i, j int) bool { return len(groups[i].tests) > len(groups[j].tests) })
	counts := make([]int, len(groups))
	for i, g := range groups {
		counts[i] = len(g.tests)
	}
	procs := allocateProcs(counts, parallelism)

	sem := semaphore.NewWeighted(int64(parallelism))
	var wg sync.WaitGroup
	for i, g := range groups {
		// acquire in order so the semaphore's FIFO queue preserves largest-first
		_ = sem.Acquire(context.Background(), int64(procs[i]))
		wg.Add(1)
		go func(g nativeGroup, procs int) {
			defer wg.Done()
			defer sem.Release(int64(procs))
			g.run(procs)
		}(g, procs[i])
	}
	wg.Wait()
}

// allocateProcs splits parallelism between groups in proportion to their test counts. Every group gets
// at least one process and never more than it has tests. The total equals parallelism when there are
// enough groups and tests to use it, and never exceeds it unless there are more groups than slots.
func allocateProcs(counts []int, parallelism int) []int {
	procs := make([]int, len(counts))
	total := 0
	for _, c := range counts {
		total += c
	}
	if len(counts) == 0 || total == 0 {
		return procs
	}
	sum := 0
	for i, c := range counts {
		procs[i] = max(1, min(c, parallelism*c/total))
		sum += procs[i]
	}
	// the minimum of one per group can push us over; take back from the least loaded groups
	for sum > parallelism {
		best := -1
		for i := range procs {
			if procs[i] > 1 && (best < 0 || counts[i]*procs[best] < counts[best]*procs[i]) {
				best = i
			}
		}
		if best < 0 {
			break // more groups than slots: one each, the caller queues the rest
		}
		procs[best]--
		sum--
	}
	// hand rounding leftovers to the groups with the most tests per process
	for sum < parallelism {
		best := -1
		for i := range procs {
			if procs[i] < counts[i] && (best < 0 || counts[i]*procs[best] > counts[best]*procs[i]) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		procs[best]++
		sum++
	}
	return procs
}

func groupByBinary(tests []*testCase) map[*extensions.TestBinary][]*testCase {
	ret := map[*extensions.TestBinary][]*testCase{}
	for _, t := range tests {
		ret[t.binary] = append(ret[t.binary], t)
	}
	return ret
}

func (q *parallelByFileTestQueue) runNativeBinary(ctx context.Context, runner *testSuiteRunnerImpl, binary *extensions.TestBinary, tests []*testCase, procs int, logDir string) {
	byName := map[string]*testCase{}
	var names []string
	// the same timeouts tests get when run one per process
	timeouts := map[string]time.Duration{}
	var duplicates []*testCase
	for _, t := range tests {
		if _, ok := byName[t.name]; ok {
			duplicates = append(duplicates, t) // e.g. --count > 1
			continue
		}
		byName[t.name] = t
		names = append(names, t.name)
		timeouts[t.name] = q.commandContext.timeout
		if t.testTimeout > 0 {
			timeouts[t.name] = t.testTimeout
		}
	}
	sort.Strings(names)

	opts := extensions.NativeRunOptions{
		Procs:       procs,
		Seed:        time.Now().UnixNano(),
		SpecTimeout: q.commandContext.timeout,
		Timeouts:    timeouts,
		LogDir:      logDir,
	}
	logrus.Infof("Running %d tests natively with %d ginkgo processes (seed %d)", len(names), procs, opts.Seed)
	env := append(os.Environ(), updateEnvVars(q.commandContext.env)...)

	err := binary.RunNative(ctx, env, opts, names, func(result *extensions.ExtensionTestResult) {
		test := byName[result.Name]
		if test == nil {
			if strings.HasPrefix(result.Name, extensions.NativeSuiteFailurePrefix) {
				q.recordNativeSuiteFailure(binary, result)
			}
			return
		}
		runner.recordCompletedTest(test, result)
	})
	if errors.Is(err, extensions.ErrNativeUnsupported) {
		logrus.Warningf("Binary does not support run-native, falling back to one process per test for %d tests", len(tests))
		execute(ctx, runner, tests, procs)
		return
	}
	if err != nil {
		logrus.WithError(err).Error("native test execution failed")
	}
	if len(duplicates) > 0 {
		execute(ctx, runner, duplicates, procs)
	}
}

// recordNativeSuiteFailure keeps a failed suite level node (BeforeSuite, ReportAfterSuite, ...) so the
// run can report it. Without this the run would pass whenever every requested test passed.
func (q *parallelByFileTestQueue) recordNativeSuiteFailure(binary *extensions.TestBinary, result *extensions.ExtensionTestResult) {
	q.nativeLock.Lock()
	defer q.nativeLock.Unlock()
	q.nativeSuiteFailures = append(q.nativeSuiteFailures, &junitapi.JUnitTestCase{
		Name: fmt.Sprintf("%s %s: %s", extensions.NativeSuiteFailurePrefix, binary.Name(),
			strings.TrimSpace(strings.TrimPrefix(result.Name, extensions.NativeSuiteFailurePrefix))),
		FailureOutput: &junitapi.FailureOutput{
			Output: result.Error + "\n" + result.Output,
		},
	})
}

// NativeSuiteFailures returns synthetic failures for suite level nodes that failed during native runs.
func (q *parallelByFileTestQueue) NativeSuiteFailures() []*junitapi.JUnitTestCase {
	q.nativeLock.Lock()
	defer q.nativeLock.Unlock()
	return append([]*junitapi.JUnitTestCase(nil), q.nativeSuiteFailures...)
}

// recordCompletedTest records a result produced outside RunOneTest, mirroring what RunOneTest records.
func (r *testSuiteRunnerImpl) recordCompletedTest(test *testCase, result *extensions.ExtensionTestResult) {
	handle := &testRunResultHandle{testRunResult: &testRunResult{name: test.name, testState: TestUnknown}}
	applyExtensionResult(handle.testRunResult, result)

	r.testOutput.monitorRecorder.AddIntervals(monitorapi.NewInterval(monitorapi.SourceE2ETest, monitorapi.Info).
		Locator(monitorapi.NewLocator().E2ETest(test.name)).
		Message(monitorapi.NewMessage().HumanMessage("started").Reason(monitorapi.E2ETestStarted)).
		Build(handle.start, handle.start))

	r.testSuiteProgress.LogTestStart(r.testOutput.out, test.name)
	recordTestResultInLogWithoutOverlap(handle, r.testOutput.testOutputLock, r.testOutput.out, r.testOutput.includeSuccessfulOutput)
	r.testSuiteProgress.TestEnded(test.name, handle)
	recordTestResultInMonitorAt(handle, r.testOutput.monitorRecorder, handle.end)
	mutateTestCaseWithResults(test, handle)
	r.maybeAbortOnFailureFn(handle)
}
