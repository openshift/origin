package ginkgo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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

	testName := test.rawName
	if testName == "" {
		testName = test.name
	}

	fmt.Fprintf(buf, "%s %s %q", os.Args[0], "run-test", testName)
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
		msg = msg.WithAnnotation(monitorapi.AnnotationStatus, "Failed").
			WithAnnotations(failureAnnotations(testRunResult.testRunResult))
	case TestFailedTimeout:
		eventLevel = monitorapi.Error
		msg = msg.WithAnnotation(monitorapi.AnnotationStatus, "Failed").Reason(monitorapi.Timeout).
			WithAnnotations(failureAnnotations(testRunResult.testRunResult))
	default:
		msg.HumanMessagef("with unexpected state: %s", testRunResult.testState)
		eventLevel = monitorapi.Error
		msg = msg.WithAnnotation(monitorapi.AnnotationStatus, "Unknown")
	}

	// Record an interval indicating that the test finished. Another interval will be created that
	// links the start/stop intervals and has the duration for the test run in e2etest.go.
	monitorRecorder.AddIntervals(monitorapi.NewInterval(monitorapi.SourceE2ETest, eventLevel).
		Locator(monitorapi.NewLocator().E2ETest(testRunResult.name)).
		Message(msg.HumanMessage("finished").Reason(monitorapi.E2ETestFinished)).BuildNow())
}

// ginkgo prints the time a spec failed, e.g.
// "[FAILED] in [BeforeEach] - k8s.io/kubernetes/openshift-hack/e2e/namespace.go:86 @ 12/06/26 10:58:11.736"
// Its time format, "01/02/06 15:04:05.999", drops trailing zeros, so the fraction has 0-3 digits.
var ginkgoFailedAtRegex = regexp.MustCompile(`\[FAILED\][^\n]* @ (\d{2}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?)`)

const maxFailureAnnotationLength = 512

// failureAnnotations extracts the summary failure line and the time of the first failure from a failed
// test's output, and whether the test is informing, so monitor tests can correlate test failures with
// cluster events. It returns only the annotations it could find.
func failureAnnotations(result *testRunResult) map[monitorapi.AnnotationKey]string {
	ret := map[monitorapi.AnnotationKey]string{}
	testOutput := result.testOutputBytes

	if result.extensionTestResult != nil && result.extensionTestResult.Lifecycle == extensiontests.LifecycleInforming {
		ret[monitorapi.AnnotationInforming] = "true"
	}

	// the first [FAILED] is the original failure; later ones are usually from cleanup.
	if m := ginkgoFailedAtRegex.FindSubmatch(testOutput); m != nil {
		// ginkgo formats this time in the local time zone of the test process, which is this process.
		// time.Parse accepts an optional fractional second after the seconds field.
		if failedAt, err := time.ParseInLocation("01/02/06 15:04:05", string(m[1]), time.Local); err == nil {
			ret[monitorapi.AnnotationFailedAt] = failedAt.UTC().Format(time.RFC3339Nano)
		}
	}

	// the same line the junit failure message starts with.
	failure := lastLinesUntil(string(testOutput), 100, "fail [")
	if strings.HasPrefix(failure, "fail [") {
		failure, _, _ = strings.Cut(failure, "\n")
		if len(failure) > maxFailureAnnotationLength {
			// cut at a rune boundary so the annotation stays valid UTF-8
			cut := maxFailureAnnotationLength
			for cut > 0 && !utf8.RuneStart(failure[cut]) {
				cut--
			}
			failure = failure[:cut]
		}
		ret[monitorapi.AnnotationFailure] = failure
	}
	return ret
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

	timeout := c.timeout
	if test.testTimeout > 0 {
		timeout = test.testTimeout
	}

	results := test.binary.RunTests(ctx, timeout, testEnv, test.name)
	ret.end = time.Now()
	if len(results) != 1 {
		fmt.Fprintf(os.Stderr, "warning: expected 1 result from external binary; received %d", len(results))
	}
	if len(results) == 0 {
		ret.testState = TestFailed
		ret.testOutputBytes = []byte("no results from external binary")
		return ret
	}

	switch results[0].Result {
	case extensiontests.ResultFailed:
		ret.testState = TestFailed
		ret.testOutputBytes = []byte(fmt.Sprintf("%s\n%s", results[0].Output, results[0].Error))
	case extensiontests.ResultPassed:
		ret.testState = TestSucceeded
	case extensiontests.ResultSkipped:
		ret.testState = TestSkipped
		ret.testOutputBytes = []byte(results[0].Output)
	}
	// Use extension-reported timestamps only when they form a complete,
	// valid, forward-running interval. Otherwise keep the orchestrator
	// wall-clock times so that test.duration always reflects real elapsed
	// time and the retry duration policy cannot be bypassed.
	extStart := extensions.Time(results[0].StartTime)
	extEnd := extensions.Time(results[0].EndTime)
	if !extStart.IsZero() && !extEnd.IsZero() && !extEnd.Before(extStart) {
		ret.start = extStart
		ret.end = extEnd
	}
	ret.extensionTestResult = results[0]
	return ret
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
