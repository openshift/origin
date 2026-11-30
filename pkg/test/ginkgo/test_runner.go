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

// RunOneTest runs a test, mutates the testCase with result, and reports the result
func (r *testSuiteRunnerImpl) RunOneTest(ctx context.Context, test *testCase) {
	if test.isOrderedGroup() {
		r.runOneOrderedGroup(ctx, test)
		return
	}

	// this construct is a little odd, but the defer statements that ensure we run at the end have the variables
	// assigned/resolved at the time defer statement is created, which means that pointer must remain consistent.
	// however, we can change the values of the content, so we assign the content lower down to have a cleaner set of
	// the many defers in this function.
	// remember that defers are last-added, first-executed.
	// Initialize with a non-nil inner struct so deferred functions can safely read fields
	testRunResult := &testRunResultHandle{testRunResult: &testRunResult{testState: TestUnknown}}

	// if we need to abort, then abort
	defer r.maybeAbortOnFailureFn(testRunResult)

	// record the test happening with the monitor
	r.testOutput.monitorRecorder.AddIntervals(monitorapi.NewInterval(monitorapi.SourceE2ETest, monitorapi.Info).
		Locator(monitorapi.NewLocator().E2ETest(test.name)).
		Message(monitorapi.NewMessage().HumanMessage("started").Reason(monitorapi.E2ETestStarted)).BuildNow())

	defer recordTestResultInMonitor(testRunResult, r.testOutput.monitorRecorder)

	// log the results to systemout
	r.testSuiteProgress.LogTestStart(r.testOutput.out, test.name)
	defer r.testSuiteProgress.TestEnded(test.name, testRunResult)
	defer recordTestResultInLogWithoutOverlap(testRunResult, r.testOutput.testOutputLock, r.testOutput.out, r.testOutput.includeSuccessfulOutput)

	testRunResult.testRunResult = r.commandContext.RunTestInNewProcess(ctx, test)
	mutateTestCaseWithResults(test, testRunResult)
}

// runOneOrderedGroup runs all members of a group unit in a single process and reports each member
// as an individual test, using the start and end times of its result.
func (r *testSuiteRunnerImpl) runOneOrderedGroup(ctx context.Context, group *testCase) {
	// The group counts as failed if any of its members failed, so that maybeAbortOnFailureFn behaves.
	groupResult := &testRunResultHandle{testRunResult: &testRunResult{name: group.name, testState: TestSucceeded}}
	defer r.maybeAbortOnFailureFn(groupResult)

	results := r.commandContext.RunOrderedGroupInNewProcess(ctx, group)
	for i, member := range group.members {
		result := results[i]
		handle := &testRunResultHandle{testRunResult: result}

		r.testOutput.monitorRecorder.AddIntervals(monitorapi.NewInterval(monitorapi.SourceE2ETest, monitorapi.Info).
			Locator(monitorapi.NewLocator().E2ETest(member.name)).
			Message(monitorapi.NewMessage().HumanMessage("started").Reason(monitorapi.E2ETestStarted)).
			Build(result.start, result.start))
		r.testSuiteProgress.LogTestStart(r.testOutput.out, member.name)

		mutateTestCaseWithResults(member, handle)

		recordTestResultInMonitorAt(handle, r.testOutput.monitorRecorder, result.end)
		r.testSuiteProgress.TestEnded(member.name, handle)
		recordTestResultInLogWithoutOverlap(handle, r.testOutput.testOutputLock, r.testOutput.out, r.testOutput.includeSuccessfulOutput)

		if isTestFailed(result.testState) {
			groupResult.testState = result.testState
		}
	}
	mutateTestCaseWithResults(group, groupResult)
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

// RunTestInNewProcess runs a test case in a different process and returns a result
func (c *commandContext) RunTestInNewProcess(ctx context.Context, test *testCase) *testRunResult {
	ret := &testRunResult{
		name:      test.name,
		testState: TestUnknown,
	}

	// if the test was already marked as skipped, skip it.
	if test.skipped {
		ret.testState = TestSkipped
		return ret
	}

	ret.start = time.Now()
	testEnv := append(os.Environ(), updateEnvVars(c.env)...)

	// Everything's been migrated to OTE, including origin itself, test spec must have a binary set
	if test.binary == nil {
		ret.testState = TestFailed
		ret.testOutputBytes = []byte("test has no binary configured; this should not be possible")
	}

	timeout := c.effectiveTimeout(test)

	results := test.binary.RunTests(ctx, timeout, testEnv, test.name)
	if len(results) != 1 {
		fmt.Fprintf(os.Stderr, "warning: expected 1 result from external binary; received %d", len(results))
	}
	if len(results) == 0 {
		ret.testState = TestFailed
		ret.testOutputBytes = []byte("no results from external binary")
		return ret
	}

	applyExtensionResult(ret, results[0])
	return ret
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

// RunOrderedGroupInNewProcess runs all members of a group unit in a single process. It returns
// one result per member, in the order of the members. Members without a result are failed.
func (c *commandContext) RunOrderedGroupInNewProcess(ctx context.Context, group *testCase) []*testRunResult {
	rets := make([]*testRunResult, len(group.members))
	for i, m := range group.members {
		rets[i] = &testRunResult{name: m.name, testState: TestUnknown}
	}

	if group.skipped {
		for _, ret := range rets {
			ret.testState = TestSkipped
		}
		return rets
	}

	start := time.Now()
	for _, ret := range rets {
		ret.start = start
	}

	if group.binary == nil {
		for _, ret := range rets {
			ret.testState = TestFailed
			ret.testOutputBytes = []byte("test has no binary configured; this should not be possible")
		}
		return rets
	}

	names := make([]string, 0, len(group.members))
	for _, m := range group.members {
		names = append(names, m.name)
	}

	testEnv := append(os.Environ(), updateEnvVars(c.env)...)
	results := group.binary.RunTests(ctx, c.effectiveTimeout(group), testEnv, names...)

	byName := make(map[string]*extensions.ExtensionTestResult, len(results))
	for _, result := range results {
		byName[result.Name] = result
	}
	for _, ret := range rets {
		result, ok := byName[ret.name]
		if !ok {
			ret.testState = TestFailed
			ret.end = time.Now()
			ret.testOutputBytes = []byte("no result from external binary")
			continue
		}
		applyExtensionResult(ret, result)
	}
	return rets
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
