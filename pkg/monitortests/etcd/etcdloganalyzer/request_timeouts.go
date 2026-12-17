package etcdloganalyzer

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/test/ginkgo/junitapi"
)

const (
	leaderDiskStallTimeoutTestName    = "[sig-etcd] e2e tests should not fail with etcd request timeouts caused by a leader disk stall"
	leadershipTransferTimeoutTestName = "[sig-etcd] e2e tests should not fail with etcd request timeouts caused by a leadership transfer"

	// A request that reaches etcd while the leader is stalled on a WAL fsync, or while leadership is
	// moving to another member, hangs and then fails about 27s later with "etcdserver: request timed out".
	// In CI the failure has landed 26.5s-30s after the stall or transfer, so look for one that overlaps
	// this window before the failure.
	causeWindowStart = 35 * time.Second
	causeWindowEnd   = 20 * time.Second
)

var etcdTimeoutFailureRegex = regexp.MustCompile(`etcdserver: (request timed out|leader changed)`)

type etcdTimeoutFailure struct {
	testName string
	failure  string
	failedAt time.Time
	// failsSuite is true when this failure fails the suite on its own: the test is not informing and
	// did not pass or skip on a retry.
	failsSuite bool
}

// etcdTimeoutFailures returns the e2e tests that failed because etcd timed out a request.
func etcdTimeoutFailures(intervals monitorapi.Intervals) []etcdTimeoutFailure {
	// A retry that passed makes the test a flake, and a retry that skipped removes the failure from the
	// suite, so in either case this failure does not fail the suite on its own.
	notFailing := map[string]bool{}
	for _, interval := range intervals {
		if interval.Source != monitorapi.SourceE2ETest || interval.Message.Reason != monitorapi.E2ETestFinished {
			continue
		}
		switch interval.Message.Annotations[monitorapi.AnnotationStatus] {
		case "Passed", "Skipped":
			testName, _ := monitorapi.E2ETestFromLocator(interval.Locator)
			notFailing[testName] = true
		}
	}

	var ret []etcdTimeoutFailure
	for _, interval := range intervals {
		if interval.Source != monitorapi.SourceE2ETest || interval.Message.Reason != monitorapi.E2ETestFinished {
			continue
		}
		failure := interval.Message.Annotations[monitorapi.AnnotationFailure]
		if !etcdTimeoutFailureRegex.MatchString(failure) {
			continue
		}
		failedAt, err := time.Parse(time.RFC3339Nano, interval.Message.Annotations[monitorapi.AnnotationFailedAt])
		if err != nil {
			continue
		}
		testName, _ := monitorapi.E2ETestFromLocator(interval.Locator)
		ret = append(ret, etcdTimeoutFailure{
			testName:   testName,
			failure:    failure,
			failedAt:   failedAt,
			failsSuite: !notFailing[testName] && interval.Message.Annotations[monitorapi.AnnotationInforming] != "true",
		})
	}
	sort.Slice(ret, func(i, j int) bool { return ret[i].failedAt.Before(ret[j].failedAt) })
	return ret
}

// testE2EFailuresCausedByEtcdTimeouts attributes e2e test failures caused by etcd request timeouts to the
// etcd event that caused them: a leader stalled on a WAL fsync (usually a slow or shared disk), or a
// planned leadership transfer, which cluster-etcd-operator does before defragmenting the leader.
// Each cause gets its own test so the rate of each can be tracked separately.
//
// A test fails only when an e2e test it attributes already fails the suite, so it never fails a job
// that would otherwise pass. When every attributed e2e failure is informing or passed on a retry, it flakes.
func testE2EFailuresCausedByEtcdTimeouts(intervals monitorapi.Intervals) []*junitapi.JUnitTestCase {
	failures := etcdTimeoutFailures(intervals)

	var stalls, transfers monitorapi.Intervals
	for _, interval := range intervals {
		if interval.Source != monitorapi.SourceEtcdLog {
			continue
		}
		switch interval.Message.Reason {
		case reasonSlowFdatasync:
			stalls = append(stalls, interval)
		case reasonLeadershipTransfer:
			transfers = append(transfers, interval)
		}
	}

	ret := attributeEtcdTimeouts(leaderDiskStallTimeoutTestName, "a leader WAL fsync stall", failures, stalls)
	return append(ret, attributeEtcdTimeouts(leadershipTransferTimeoutTestName, "a leadership transfer", failures, transfers)...)
}

// attributeEtcdTimeouts fails testName if any failure has a cause interval overlapping the window before
// it. The failure is a flake unless one of those e2e failures fails the suite.
func attributeEtcdTimeouts(testName, cause string, failures []etcdTimeoutFailure, causes monitorapi.Intervals) []*junitapi.JUnitTestCase {
	passed := &junitapi.JUnitTestCase{Name: testName}

	var matches []string
	failsSuite := false
	for _, failure := range failures {
		windowStart, windowEnd := failure.failedAt.Add(-causeWindowStart), failure.failedAt.Add(-causeWindowEnd)
		for _, event := range causes {
			if event.From.After(windowEnd) || event.To.Before(windowStart) {
				continue
			}
			failsSuite = failsSuite || failure.failsSuite
			matches = append(matches, fmt.Sprintf("e2e test %q failed at %s, %.1fs after %s: %s\n  %s",
				failure.testName,
				failure.failedAt.UTC().Format("15:04:05.000"),
				failure.failedAt.Sub(event.From).Seconds(),
				event.Locator.OldLocator(),
				event.Message.HumanMessage,
				failure.failure,
			))
		}
	}
	if len(matches) == 0 {
		return []*junitapi.JUnitTestCase{passed}
	}

	failed := &junitapi.JUnitTestCase{
		Name: testName,
		FailureOutput: &junitapi.FailureOutput{
			Output: fmt.Sprintf("e2e tests failed with etcd request timeouts %s-%s after %s:\n\n%s",
				causeWindowEnd, causeWindowStart, cause, strings.Join(matches, "\n\n")),
		},
	}
	if failsSuite {
		return []*junitapi.JUnitTestCase{failed}
	}
	return []*junitapi.JUnitTestCase{failed, passed}
}
