package ginkgo

import (
	"context"
	"errors"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/test/extensions"
)

// ExecuteNative runs tests by handing each extension binary its whole set of tests in one native Ginkgo
// invocation (`run-native`), instead of one process per test. Ginkgo schedules the specs across its own
// long-lived worker processes, which gives Ordered containers with BeforeAll/AfterAll their real
// semantics. Tests marked [Serial] run afterwards, one binary at a time, with a single worker.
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

	serial, parallel := splitTests(toRun, isSerialTest)
	parallelByBinary := groupByBinary(parallel)

	var wg sync.WaitGroup
	for binary, binTests := range parallelByBinary {
		// share parallelism between binaries in proportion to how many tests each one has
		procs := max(1, (parallelism*len(binTests)+len(parallel)-1)/len(parallel))
		wg.Add(1)
		go func(binary *extensions.TestBinary, binTests []*testCase, procs int) {
			defer wg.Done()
			q.runNativeBinary(ctx, runner, binary, binTests, procs, logDir)
		}(binary, binTests, procs)
	}
	wg.Wait()

	for binary, binTests := range groupByBinary(serial) {
		if ctx.Err() != nil {
			return
		}
		q.runNativeBinary(ctx, runner, binary, binTests, 1, logDir)
	}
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
	var duplicates []*testCase
	for _, t := range tests {
		if _, ok := byName[t.name]; ok {
			duplicates = append(duplicates, t) // e.g. --count > 1
			continue
		}
		byName[t.name] = t
		names = append(names, t.name)
	}
	sort.Strings(names)

	opts := extensions.NativeRunOptions{
		Procs:       procs,
		Seed:        time.Now().UnixNano(),
		SpecTimeout: q.commandContext.timeout,
		LogDir:      logDir,
	}
	logrus.Infof("Running %d tests natively with %d ginkgo processes (seed %d)", len(names), procs, opts.Seed)
	env := append(os.Environ(), updateEnvVars(q.commandContext.env)...)

	err := binary.RunNative(ctx, env, opts, names, func(result *extensions.ExtensionTestResult) {
		test := byName[result.Name]
		if test == nil {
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
