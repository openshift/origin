package ginkgo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"

	"github.com/openshift/origin/pkg/test/extensions"

	"k8s.io/kubernetes/test/e2e/framework"

	"github.com/openshift/origin/pkg/clioptions/clusterdiscovery"
	"github.com/openshift/origin/pkg/monitor/monitorapi"
)

type testSuiteRunner interface {
	RunOneTest(ctx context.Context, test *testCase)
}

// testRunner contains all the content required to run a test.  It must be threadsafe and must be re-useable
// across multiple parallel RunOneTest invocations.
type testSuiteRunnerImpl struct {
	commandContext        *commandContext
	testOutput            testOutputConfig
	testSuiteProgress     *testSuiteProgress
	maybeAbortOnFailureFn testAbortFunc
}

// RunOneTest runs a test, mutates the testCase with result, and reports the result.
// For a group unit all members run in a single process and are reported individually.
func (r *testSuiteRunnerImpl) RunOneTest(ctx context.Context, test *testCase) {
	units := test.units()
	isGroup := test.isOrderedGroup()

	// The unit counts as failed if any of its tests failed, so that maybeAbortOnFailureFn behaves.
	unitResult := &testRunResultHandle{testRunResult: &testRunResult{name: test.name, testState: TestUnknown}}
	defer r.maybeAbortOnFailureFn(unitResult)

	if isGroup {
		r.testSuiteProgress.LogGroupStart(r.testOutput.out, test.name, len(units))
	} else {
		r.recordStarted(test.name, time.Now())
		r.testSuiteProgress.LogTestStart(r.testOutput.out, test.name)
	}

	results := r.commandContext.RunTestInNewProcess(ctx, test)
	for i, unit := range units {
		result := results[i]
		handle := &testRunResultHandle{testRunResult: result}

		finishedAt := time.Now()
		if isGroup {
			// Members ran one after another, so only their own times tell when each of them ran.
			r.recordStarted(unit.name, result.start)
			r.testSuiteProgress.LogTestStart(r.testOutput.out, unit.name)
			if !result.end.IsZero() {
				finishedAt = result.end
			}
		}

		mutateTestCaseWithResults(unit, handle)

		recordTestResultInLogWithoutOverlap(handle, r.testOutput.testOutputLock, r.testOutput.out, r.testOutput.includeSuccessfulOutput)
		r.testSuiteProgress.TestEnded(unit.name, handle)
		recordTestResultInMonitorAt(handle, r.testOutput.monitorRecorder, finishedAt)

		if i == 0 || isTestFailed(result.testState) {
			unitResult.testState = result.testState
		}
	}
	if isGroup {
		mutateTestCaseWithResults(test, unitResult)
	}
}

func (r *testSuiteRunnerImpl) recordStarted(name string, at time.Time) {
	r.testOutput.monitorRecorder.AddIntervals(monitorapi.NewInterval(monitorapi.SourceE2ETest, monitorapi.Info).
		Locator(monitorapi.NewLocator().E2ETest(name)).
		Message(monitorapi.NewMessage().HumanMessage("started").Reason(monitorapi.E2ETestStarted)).
		Build(at, at))
}

func mutateTestCaseWithResults(test *testCase, testRunResult *testRunResultHandle) {
	test.start = testRunResult.start
	test.end = testRunResult.end

	// now set the content of the test we know after running the test.
	duration := testRunResult.end.Sub(testRunResult.start).Round(time.Second / 10)
	if duration > time.Minute {
		duration = duration.Round(time.Second)
	}
	test.duration = duration

	test.testOutputBytes = testRunResult.testOutputBytes

	test.extensionTestResult = testRunResult.extensionTestResult

	switch testRunResult.testState {
	case TestFlaked:
		test.flake = true
		test.failed = false
		test.skipped = false
		test.success = false
		test.timedOut = false
	case TestSucceeded:
		test.flake = false
		test.failed = false
		test.skipped = false
		test.success = true
		test.timedOut = false
	case TestSkipped:
		test.flake = false
		test.failed = false
		test.skipped = true
		test.success = false
		test.timedOut = false
	case TestFailed:
		test.flake = false
		test.failed = true
		test.skipped = false
		test.success = false
		test.timedOut = false
	case TestFailedTimeout:
		test.flake = false
		test.failed = true
		test.skipped = false
		test.success = false
		test.timedOut = true
	case TestUnknown:
		test.flake = false
		test.failed = true
		test.skipped = false
		test.success = false
		test.timedOut = false
	default:
		panic("unhandled test case state")
	}
}

type commandContext struct {
	env     []string
	timeout time.Duration

	testOutputConfig testOutputConfig
}

type testOutputConfig struct {
	testOutputLock  *sync.Mutex
	out             io.Writer
	monitorRecorder monitorapi.Recorder

	includeSuccessfulOutput bool
}

type testRunResultHandle struct {
	*testRunResult
}

type testRunResult struct {
	name                string
	start               time.Time
	end                 time.Time
	testState           TestState
	testOutputBytes     []byte
	extensionTestResult *extensions.ExtensionTestResult
}

func (r testRunResult) duration() time.Duration {
	duration := r.end.Sub(r.start).Round(time.Second / 10)
	if duration > time.Minute {
		duration = duration.Round(time.Second)
	}
	return duration
}

type TestState string

const (
	TestSucceeded     TestState = "Success"
	TestFailed        TestState = "Failed"
	TestFailedTimeout TestState = "TimedOut"
	TestFlaked        TestState = "Flaked"
	TestSkipped       TestState = "Skipped"
	TestUnknown       TestState = "Unknown"
)

func isTestFailed(testState TestState) bool {
	switch testState {
	case TestSucceeded:
		return false
	case TestFlaked:
		return false
	case TestSkipped:
		return false
	}
	return true
}

// testOutputLock prevents parallel tests from interleaving their output.
func newTestOutputConfig(testOutputLock *sync.Mutex, out io.Writer, monitorRecorder monitorapi.Recorder, includeSuccessfulOutput bool) testOutputConfig {
	return testOutputConfig{
		testOutputLock:          testOutputLock,
		out:                     out,
		monitorRecorder:         monitorRecorder,
		includeSuccessfulOutput: includeSuccessfulOutput,
	}
}

// construction provided so that if we add anything, we get a compile failure for all callers instead of weird behavior
func newCommandContext(env []string, timeout time.Duration) *commandContext {
	return &commandContext{
		env:     env,
		timeout: timeout,
	}
}

func (c *commandContext) commandString(test *testCase) string {
	buf := &bytes.Buffer{}
	envs := updateEnvVars(c.env)
	for _, env := range envs {
		parts := strings.SplitN(env, "=", 2)
		fmt.Fprintf(buf, "%s=%q ", parts[0], parts[1])
	}

	names := []string{test.rawName}
	if test.isOrderedGroup() {
		names = names[:0]
		for _, m := range test.members {
			names = append(names, m.rawName)
		}
	} else if test.rawName == "" {
		names[0] = test.name
	}

	fmt.Fprintf(buf, "%s %s", os.Args[0], "run-test")
	for _, name := range names {
		fmt.Fprintf(buf, " %q", name)
	}
	return buf.String()
}

func recordTestResultInLogWithoutOverlap(testRunResult *testRunResultHandle, testOutputLock *sync.Mutex, out io.Writer, includeSuccessfulOutput bool) {
	testOutputLock.Lock()
	defer testOutputLock.Unlock()

	recordTestResultInLog(testRunResult, out, includeSuccessfulOutput)
}

func recordTestResultInLog(testRunResult *testRunResultHandle, out io.Writer, includeSuccessfulOutput bool) {
	if testRunResult == nil {
		fmt.Fprintln(os.Stderr, "testRunResult is nil")
		return
	}
	if testRunResult.testRunResult == nil {
		fmt.Fprintln(os.Stderr, "testRunResult.testRunResult is nil")
		return
	}

	// output the status of the test
	switch testRunResult.testState {
	case TestFlaked:
		out.Write(testRunResult.testOutputBytes)
		fmt.Fprintln(out)
		fmt.Fprintf(out, "flaked: (%s) %s %q\n\n", testRunResult.duration(), testRunResult.end.UTC().Format("2006-01-02T15:04:05"), testRunResult.name)
	case TestSucceeded:
		if includeSuccessfulOutput {
			out.Write(testRunResult.testOutputBytes)
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "passed: (%s) %s %q\n\n", testRunResult.duration(), testRunResult.end.UTC().Format("2006-01-02T15:04:05"), testRunResult.name)
	case TestSkipped:
		if includeSuccessfulOutput {
			out.Write(testRunResult.testOutputBytes)
			fmt.Fprintln(out)
		} else {
			message := lastLinesUntil(string(testRunResult.testOutputBytes), 100, "skip [")
			if len(message) > 0 {
				fmt.Fprintln(out, message)
				fmt.Fprintln(out)
			}
		}
		fmt.Fprintf(out, "skipped: (%s) %s %q\n\n", testRunResult.duration(), testRunResult.end.UTC().Format("2006-01-02T15:04:05"), testRunResult.name)
	case TestFailed, TestFailedTimeout:
		out.Write(testRunResult.testOutputBytes)
		fmt.Fprintln(out)
		fmt.Fprintf(out, "failed: (%s) %s %q\n\n", testRunResult.duration(), testRunResult.end.UTC().Format("2006-01-02T15:04:05"), testRunResult.name)
	default:
		out.Write(testRunResult.testOutputBytes)
		fmt.Fprintln(out)
		fmt.Fprintf(out, "UNKNOWN_TEST_STATE=%q: (%s) %s %q\n\n", testRunResult.testState, testRunResult.duration(), testRunResult.end.UTC().Format("2006-01-02T15:04:05"), testRunResult.name)
	}
}

func recordTestResultInMonitor(testRunResult *testRunResultHandle, monitorRecorder monitorapi.Recorder) {
	recordTestResultInMonitorAt(testRunResult, monitorRecorder, time.Now())
}

func recordTestResultInMonitorAt(testRunResult *testRunResultHandle, monitorRecorder monitorapi.Recorder, at time.Time) {
	if testRunResult == nil {
		fmt.Fprintln(os.Stderr, "testRunResult is nil")
		return
	}

	if testRunResult.testRunResult == nil {
		fmt.Fprintln(os.Stderr, "testRunResult.testRunResult is nil")
		return
	}

	eventLevel := monitorapi.Warning

	msg := monitorapi.NewMessage().HumanMessage("e2e test finished")

	switch testRunResult.testState {
	case TestFlaked:
		eventLevel = monitorapi.Error
		msg = msg.WithAnnotation(monitorapi.AnnotationStatus, "Flaked")
	case TestSucceeded:
		eventLevel = monitorapi.Info
		msg = msg.WithAnnotation(monitorapi.AnnotationStatus, "Passed")
	case TestSkipped:
		eventLevel = monitorapi.Info
		msg = msg.WithAnnotation(monitorapi.AnnotationStatus, "Skipped")
	case TestFailed:
		eventLevel = monitorapi.Error
		msg = msg.WithAnnotation(monitorapi.AnnotationStatus, "Failed")
	case TestFailedTimeout:
		eventLevel = monitorapi.Error
		msg = msg.WithAnnotation(monitorapi.AnnotationStatus, "Failed").Reason(monitorapi.Timeout)
	default:
		msg.HumanMessagef("with unexpected state: %s", testRunResult.testState)
		eventLevel = monitorapi.Error
		msg = msg.WithAnnotation(monitorapi.AnnotationStatus, "Unknown")
	}

	// Record an interval indicating that the test finished. Another interval will be created that
	// links the start/stop intervals and has the duration for the test run in e2etest.go.
	monitorRecorder.AddIntervals(monitorapi.NewInterval(monitorapi.SourceE2ETest, eventLevel).
		Locator(monitorapi.NewLocator().E2ETest(testRunResult.name)).
		Message(msg.HumanMessage("finished").Reason(monitorapi.E2ETestFinished)).Build(at, at))
}

// RunTestInNewProcess runs a test case in a different process and returns one result per unit:
// a single result for a test, one result per member for a group unit. A unit that gets no result
// from the binary is failed.
func (c *commandContext) RunTestInNewProcess(ctx context.Context, test *testCase) []*testRunResult {
	units := test.units()
	rets := make([]*testRunResult, len(units))
	for i, u := range units {
		rets[i] = &testRunResult{name: u.name, testState: TestUnknown}
	}
	setAll := func(state TestState, output string) {
		for _, ret := range rets {
			ret.testState = state
			if output != "" {
				ret.testOutputBytes = []byte(output)
			}
		}
	}

	// if the test was already marked as skipped, skip it.
	if test.skipped {
		setAll(TestSkipped, "")
		return rets
	}

	start := time.Now()
	for _, ret := range rets {
		ret.start = start
	}

	// Everything's been migrated to OTE, including origin itself, test spec must have a binary set
	if test.binary == nil {
		setAll(TestFailed, "test has no binary configured; this should not be possible")
		return rets
	}

	names := make([]string, len(units))
	for i, u := range units {
		names[i] = u.name
	}

	testEnv := append(os.Environ(), updateEnvVars(c.env)...)
	results := test.binary.RunTests(ctx, c.effectiveTimeout(test), testEnv, names...)
	if len(results) != len(units) {
		fmt.Fprintf(os.Stderr, "warning: expected %d results from external binary; received %d\n", len(units), len(results))
	}

	byName := make(map[string]*extensions.ExtensionTestResult, len(results))
	for _, result := range results {
		byName[result.Name] = result
	}
	for i, ret := range rets {
		result, ok := byName[ret.name]
		if !ok && len(units) == 1 && len(results) == 1 {
			// A single test is not matched by name, as it never was.
			result, ok = results[0], true
		}
		if !ok {
			ret.testState = TestFailed
			ret.end = time.Now()
			ret.testOutputBytes = []byte("no result from external binary")
			continue
		}
		applyExtensionResult(rets[i], result)
	}
	return rets
}

// effectiveTimeout returns the timeout of a test. For a group unit it is the sum of the timeouts
// of its members, since they run one after another in a single process.
func (c *commandContext) effectiveTimeout(test *testCase) time.Duration {
	if test.isOrderedGroup() {
		var total time.Duration
		for _, m := range test.members {
			total += c.effectiveTimeout(m)
		}
		return total
	}
	if test.testTimeout > 0 {
		return test.testTimeout
	}
	return c.timeout
}

// applyExtensionResult maps the result reported by an extension binary onto ret.
func applyExtensionResult(ret *testRunResult, result *extensions.ExtensionTestResult) {
	switch result.Result {
	case extensiontests.ResultFailed:
		ret.testState = TestFailed
		ret.testOutputBytes = []byte(fmt.Sprintf("%s\n%s", result.Output, result.Error))
	case extensiontests.ResultPassed:
		ret.testState = TestSucceeded
	case extensiontests.ResultSkipped:
		ret.testState = TestSkipped
		ret.testOutputBytes = []byte(result.Output)
	}
	ret.start = extensions.Time(result.StartTime)
	ret.end = extensions.Time(result.EndTime)
	ret.extensionTestResult = result
}

func updateEnvVars(envs []string) []string {
	result := []string{}
	for _, env := range envs {
		if !strings.HasPrefix(env, "TEST_PROVIDER") {
			result = append(result, env)
		}
	}
	// copied from provider.go
	// TODO: add error handling, and maybe turn this into sharable helper?
	config := &clusterdiscovery.ClusterConfiguration{}
	if clientConfig, err := framework.LoadConfig(true); err == nil {
		if clusterState, err := clusterdiscovery.DiscoverClusterState(clientConfig); err == nil && clusterState != nil {
			if loaded, err := clusterdiscovery.LoadConfig(clusterState); err == nil && loaded != nil {
				config = loaded
			}
		}
	}
	if len(config.ProviderName) == 0 {
		config.ProviderName = "skeleton"
	}
	if provider, err := json.Marshal(config); err == nil {
		result = append(result, fmt.Sprintf("TEST_PROVIDER=%s", provider))
	} else {
		// fallback to a minimal default if marshal fails for any reason
		result = append(result, "TEST_PROVIDER=\"{\\\"ProviderName\\\":\\\"skeleton\\\"}\"")
	}
	return result
}
