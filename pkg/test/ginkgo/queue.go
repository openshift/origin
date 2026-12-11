package ginkgo

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/openshift-eng/openshift-tests-extension/pkg/execution"
)

// parallelByFileTestQueue runs tests in parallel unless they have
// the `[Serial]` tag on their name or if another test with the
// testExclusion field is currently running. Serial tests are
// defered until all other tests are completed.
type parallelByFileTestQueue struct {
	commandContext *commandContext
}

// TestScheduler hands out single tests. Only the NodeResource runner implements it; the ordinary queue
// schedules units through execution.ResourceScheduler.
type TestScheduler interface {
	// GetNextTestToRun blocks until a test is available, then returns it.
	// Returns nil when all tests have been distributed (queue is empty) or context is cancelled.
	// When a test is returned, it is atomically removed from queue and marked as running.
	// This method can be safely called from multiple goroutines concurrently.
	GetNextTestToRun(ctx context.Context) *testCase

	// MarkTestComplete marks a test as complete, cleaning up its conflicts and taints.
	// This may unblock other tests that were waiting.
	// This method can be safely called from multiple goroutines concurrently.
	MarkTestComplete(test *testCase)
}

func newParallelTestQueue(commandContext *commandContext) *parallelByFileTestQueue {
	return &parallelByFileTestQueue{
		commandContext: commandContext,
	}
}

// OutputCommand prints to stdout what would have been executed.
func (q *parallelByFileTestQueue) OutputCommands(ctx context.Context, units []*testUnit, out io.Writer) {
	// for some reason we split the serial and parallel when printing the command
	serial, parallel := splitTests(units, isSerialUnit)

	for _, curr := range parallel {
		commandString := q.commandContext.commandString(curr)
		fmt.Fprintln(out, commandString)
	}
	for _, curr := range serial {
		commandString := q.commandContext.commandString(curr)
		fmt.Fprintln(out, commandString)
	}
}

// testAbortFunc can be called to abort the running tests.
type testAbortFunc func(testRunResult *testRunResultHandle)

func neverAbort(_ *testRunResultHandle) {}

// abortOnFailure returns an abort function and a context that will be cancelled on the abort.
func abortOnFailure(parentContext context.Context) (testAbortFunc, context.Context) {
	testCtx, cancelFn := context.WithCancel(parentContext)
	return func(testRunResult *testRunResultHandle) {
		if isTestFailed(testRunResult.testState) {
			cancelFn()
		}
	}, testCtx
}

// runTestsUntilDone continuously gets tests from the scheduler, runs them, and marks them complete.
// GetNextTestToRun() blocks internally when no tests are runnable and returns nil when all tests are distributed
// or context is cancelled. Returns when there are no more tests to take from the queue or context is cancelled.
func runTestsUntilDone(ctx context.Context, scheduler TestScheduler, testSuiteRunner testSuiteRunner) {
	for {
		test := scheduler.GetNextTestToRun(ctx)
		if test == nil {
			return
		}
		testSuiteRunner.RunUnit(ctx, singletonUnit(test))
		scheduler.MarkTestComplete(test)
	}
}

// tests are currently being mutated during the run process.
func (q *parallelByFileTestQueue) Execute(ctx context.Context, units []*testUnit, parallelism int, testOutput testOutputConfig, maybeAbortOnFailureFn testAbortFunc) {
	testSuiteProgress := newTestSuiteProgress(countTests(units))
	testSuiteRunner := &testSuiteRunnerImpl{
		commandContext:        q.commandContext,
		testOutput:            testOutput,
		testSuiteProgress:     testSuiteProgress,
		maybeAbortOnFailureFn: maybeAbortOnFailureFn,
	}

	execute(ctx, testSuiteRunner, units, parallelism)
}

// execute is a convenience for unit testing
func execute(ctx context.Context, testSuiteRunner testSuiteRunner, units []*testUnit, parallelism int) {
	if ctx.Err() != nil {
		return
	}

	// Split units into two categories: serial and parallel (including isolated)
	serial, parallel := splitTests(units, isSerialUnit)

	if len(parallel) > 0 {
		scheduler, err := execution.NewResourceScheduler(parallel, nil)
		if err != nil {
			// Without pools only empty or repeated units are rejected, which planning never produces.
			panic(err)
		}
		execution.Run[*testCase](ctx, scheduler, parallelism, func(ctx context.Context, unit *testUnit) {
			testSuiteRunner.RunUnit(ctx, unit)
		})
	}

	// Run serial units sequentially at the end
	for _, unit := range serial {
		if ctx.Err() != nil {
			return
		}
		testSuiteRunner.RunUnit(ctx, unit)
	}
}

func isSerialTest(test *testCase) bool {
	return strings.Contains(test.name, "[Serial]")
}

func copyTests(tests []*testCase) []*testCase {
	copied := make([]*testCase, 0, len(tests))
	for _, t := range tests {
		c := *t
		copied = append(copied, &c)
	}
	return copied
}

func splitTests[T any](tests []T, fn func(T) bool) (a, b []T) {
	for _, t := range tests {
		if fn(t) {
			a = append(a, t)
		} else {
			b = append(b, t)
		}
	}
	return a, b
}
