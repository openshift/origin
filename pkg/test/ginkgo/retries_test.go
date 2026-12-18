package ginkgo

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	"github.com/openshift/origin/pkg/test/extensions"
)

func TestRetryOnceStrategy_ShouldRetryTest_Allowlist(t *testing.T) {
	tests := []struct {
		name         string
		allowedTests map[string]bool
		testName     string
		wantRetry    bool
	}{
		{
			name:         "test_on_allowlist_gets_retry",
			allowedTests: map[string]bool{"[sig-network] some flaky test": true},
			testName:     "[sig-network] some flaky test",
			wantRetry:    true,
		},
		{
			name:         "test_not_on_allowlist_gets_no_retry",
			allowedTests: map[string]bool{"[sig-network] some flaky test": true},
			testName:     "[sig-node] some other test",
			wantRetry:    false,
		},
		{
			name:         "empty_allowlist_blocks_all",
			allowedTests: map[string]bool{},
			testName:     "[sig-network] some flaky test",
			wantRetry:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			strategy := &RetryOnceStrategy{AllowedRetryTests: tt.allowedTests}
			tc := &testCase{name: tt.testName, failed: true}

			if got := strategy.GetMaxRetries(tc); (got == 1) != tt.wantRetry {
				t.Errorf("GetMaxRetries() = %d, wantRetry = %v", got, tt.wantRetry)
			}

			attempts := []*testCase{tc}
			if got := strategy.ShouldContinue(tc, attempts, 2); got != tt.wantRetry {
				t.Errorf("ShouldContinue() = %v, wantRetry = %v", got, tt.wantRetry)
			}
		})
	}
}

func TestLoadRetryAllowedTests(t *testing.T) {
	// Verify the embedded YAML file can be parsed without error.
	tests := loadRetryAllowedTests()
	if tests == nil {
		t.Error("loadRetryAllowedTests returned nil, expected an initialized map")
	}
}

// createAttempts creates a slice of test attempts with the specified number of successes and failures
func createAttempts(successes, failures int) []*testCase {
	var attempts []*testCase

	// Add failures first
	for i := 0; i < failures; i++ {
		attempts = append(attempts, &testCase{
			name:   "test-failure",
			failed: true,
		})
	}

	// Add successes
	for i := 0; i < successes; i++ {
		attempts = append(attempts, &testCase{
			name:    "test-success",
			success: true,
		})
	}

	return attempts
}

func TestAggressiveRetryStrategy_EarlyTermination(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3) // max 10 retries, need 3 failures to fail

	tests := []struct {
		name             string
		existingAttempts []*testCase
		attemptNumber    int
		expectedContinue bool
		description      string
	}{
		{
			name:             "should_continue_early_attempts",
			existingAttempts: createAttempts(0, 1), // 1 failure
			attemptNumber:    2,
			expectedContinue: true,
			description:      "Should continue when we have 1 failure and can still reach 3",
		},
		{
			name:             "should_stop_when_impossible_to_fail",
			existingAttempts: createAttempts(8, 1), // 1 failure, 8 successes = 9 attempts total
			attemptNumber:    10,                   // on attempt 10 (last possible)
			expectedContinue: false,
			description:      "Should stop when only 1 attempt left but need 2 more failures (impossible)",
		},
		{
			name:             "should_continue_when_still_possible",
			existingAttempts: createAttempts(6, 1), // 1 failure, 6 successes = 7 attempts total
			attemptNumber:    8,                    // on attempt 8
			expectedContinue: true,
			description:      "Should continue when 3 attempts left and need 2 more failures (possible)",
		},
		{
			name:             "should_stop_when_threshold_reached",
			existingAttempts: createAttempts(0, 3), // 3 failures
			attemptNumber:    4,
			expectedContinue: false,
			description:      "Should stop when failure threshold is already reached",
		},
		{
			name:             "should_stop_at_max_attempts",
			existingAttempts: createAttempts(9, 1), // 1 failure, 9 successes = 10 attempts total
			attemptNumber:    11,                   // on attempt 11 (exceeds max of 10)
			expectedContinue: false,
			description:      "Should stop when max attempts exceeded",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Use the first attempt as the original test case, all attempts as allAttempts
			originalTest := tt.existingAttempts[0]
			result := strategy.ShouldContinue(originalTest, tt.existingAttempts, tt.attemptNumber)
			if result != tt.expectedContinue {
				t.Errorf("%s: expected %v, got %v", tt.description, tt.expectedContinue, result)
			}
		})
	}
}

func TestAggressiveRetryStrategy_EarlyTerminationEdgeCases(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(5, 2) // max 5 retries, need 2 failures to fail

	tests := []struct {
		name             string
		existingAttempts []*testCase
		attemptNumber    int
		expectedContinue bool
		description      string
	}{
		{
			name:             "exactly_at_boundary",
			existingAttempts: createAttempts(3, 1), // 1 failure, 3 successes = 4 attempts total
			attemptNumber:    5,                    // on attempt 5 (last possible)
			expectedContinue: true,
			description:      "Should continue when exactly at boundary - 1 failure + 1 remaining = 2 possible",
		},
		{
			name:             "just_past_boundary",
			existingAttempts: createAttempts(4, 1), // 1 failure, 4 successes = 5 attempts total
			attemptNumber:    6,                    // on attempt 6 (exceeds max)
			expectedContinue: false,
			description:      "Should stop when past max attempts",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Use the first attempt as the original test case, all attempts as allAttempts
			originalTest := tt.existingAttempts[0]
			result := strategy.ShouldContinue(originalTest, tt.existingAttempts, tt.attemptNumber)
			if result != tt.expectedContinue {
				t.Errorf("%s: expected %v, got %v", tt.description, tt.expectedContinue, result)
			}
		})
	}
}

func TestAggressiveRetryStrategy_DurationLimit(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3)

	// Create attempts where the original test exceeds duration limit
	attempts := []*testCase{
		{
			name:     "test-long-duration",
			duration: 5 * time.Minute, // exceeds 4 minute limit
			failed:   true,
		},
	}

	result := strategy.ShouldContinue(attempts[0], attempts, 2)
	if result != false {
		t.Errorf("Expected false for test exceeding duration limit, got %v", result)
	}
}

func makeBlockingTest(name string) *testCase {
	return &testCase{
		name:   name,
		failed: true,
		extensionTestResult: &extensions.ExtensionTestResult{
			ExtensionTestResult: &extensiontests.ExtensionTestResult{
				Lifecycle: extensiontests.LifecycleBlocking,
			},
		},
	}
}

func makeInformingTest(name string) *testCase {
	return &testCase{
		name:   name,
		failed: true,
		extensionTestResult: &extensions.ExtensionTestResult{
			ExtensionTestResult: &extensiontests.ExtensionTestResult{
				Lifecycle: extensiontests.LifecycleInforming,
			},
		},
	}
}

func makeNoMetadataTest(name string) *testCase {
	return &testCase{
		name:   name,
		failed: true,
	}
}

func TestIsBlockingFailure(t *testing.T) {
	tests := []struct {
		name      string
		test      *testCase
		wantBlock bool
	}{
		{
			name:      "blocking_lifecycle_is_blocking",
			test:      makeBlockingTest("blocking-test"),
			wantBlock: true,
		},
		{
			name:      "informing_lifecycle_is_not_blocking",
			test:      makeInformingTest("informing-test"),
			wantBlock: false,
		},
		{
			name:      "nil_extension_result_is_blocking",
			test:      makeNoMetadataTest("no-metadata-test"),
			wantBlock: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isBlockingFailure(tt.test)
			if got != tt.wantBlock {
				t.Errorf("isBlockingFailure() = %v, want %v", got, tt.wantBlock)
			}
		})
	}
}

func TestAggressiveRetryStrategy_InformingTestsExcluded(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(aggressiveMaxRetries, aggressiveMinFailureThreshold)

	tests := []struct {
		name        string
		failing     []*testCase
		wantRetry   bool
		description string
	}{
		{
			name: "informing_only_failures_no_retry",
			failing: func() []*testCase {
				return []*testCase{
					makeInformingTest("informing-1"),
					makeInformingTest("informing-2"),
				}
			}(),
			wantRetry:   false,
			description: "All-informing failures should result in empty retry candidates",
		},
		{
			name: "blocking_failures_within_gate_triggers_retry",
			failing: func() []*testCase {
				return []*testCase{
					makeBlockingTest("blocking-1"),
					makeBlockingTest("blocking-2"),
				}
			}(),
			wantRetry:   true,
			description: "Blocking failures within the gate should trigger retries",
		},
		{
			name: "mixed_blocking_under_gate_after_filtering",
			failing: func() []*testCase {
				var f []*testCase
				for i := 0; i < 4; i++ {
					f = append(f, makeBlockingTest("blocking-"+string(rune('a'+i))))
				}
				for i := 0; i < 3; i++ {
					f = append(f, makeInformingTest("informing-"+string(rune('a'+i))))
				}
				return f
			}(),
			wantRetry:   true,
			description: "4 blocking + 3 informing = 7 total, but only 4 blocking count toward gate (<=5)",
		},
		{
			name: "mixed_blocking_over_gate_without_filtering",
			failing: func() []*testCase {
				var f []*testCase
				for i := 0; i < 3; i++ {
					f = append(f, makeBlockingTest("blocking-"+string(rune('a'+i))))
				}
				for i := 0; i < 4; i++ {
					f = append(f, makeInformingTest("informing-"+string(rune('a'+i))))
				}
				return f
			}(),
			wantRetry:   true,
			description: "3 blocking + 4 informing = 7 total, but only 3 blocking count toward gate (<=5)",
		},
		{
			name: "blocking_over_gate",
			failing: func() []*testCase {
				var f []*testCase
				for i := 0; i < 6; i++ {
					f = append(f, makeBlockingTest("blocking-"+string(rune('a'+i))))
				}
				return f
			}(),
			wantRetry:   false,
			description: "6 blocking failures exceeds the 5-failure gate",
		},
		{
			name: "blocking_at_gate_with_informing",
			failing: func() []*testCase {
				var f []*testCase
				for i := 0; i < 5; i++ {
					f = append(f, makeBlockingTest("blocking-"+string(rune('a'+i))))
				}
				for i := 0; i < 10; i++ {
					f = append(f, makeInformingTest("informing-"+string(rune('a'+i))))
				}
				return f
			}(),
			wantRetry:   true,
			description: "5 blocking + 10 informing: only blocking count, 5 <= 5 passes gate",
		},
		{
			name: "no_metadata_treated_as_blocking",
			failing: func() []*testCase {
				return []*testCase{
					makeNoMetadataTest("legacy-1"),
					makeNoMetadataTest("legacy-2"),
				}
			}(),
			wantRetry:   true,
			description: "Tests with no extension metadata are treated as blocking",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var retryCandidates []*testCase
			for _, test := range tt.failing {
				if isBlockingFailure(test) {
					retryCandidates = append(retryCandidates, test)
				}
			}

			got := strategy.ShouldAttemptRetries(retryCandidates, &TestSuite{})
			if got != tt.wantRetry {
				t.Errorf("%s: ShouldAttemptRetries(filtered) = %v, want %v (total=%d, blocking=%d)",
					tt.description, got, tt.wantRetry, len(tt.failing), len(retryCandidates))
			}
		})
	}
}

func TestInformingResultsPreservedAfterRetryFiltering(t *testing.T) {
	allFailing := []*testCase{
		makeBlockingTest("blocking-1"),
		makeInformingTest("informing-1"),
		makeInformingTest("informing-2"),
		makeBlockingTest("blocking-2"),
	}

	var retryCandidates []*testCase
	var informingNotRetried []*testCase
	for _, test := range allFailing {
		if isBlockingFailure(test) {
			retryCandidates = append(retryCandidates, test)
		} else {
			informingNotRetried = append(informingNotRetried, test)
		}
	}

	if len(retryCandidates) != 2 {
		t.Errorf("expected 2 retry candidates, got %d", len(retryCandidates))
	}
	if len(informingNotRetried) != 2 {
		t.Errorf("expected 2 informing tests preserved, got %d", len(informingNotRetried))
	}

	failing := append(retryCandidates, informingNotRetried...)
	if len(failing) != 4 {
		t.Errorf("expected 4 total failures after merge, got %d", len(failing))
	}

	var blockingAfterMerge, informingAfterMerge int
	for _, test := range failing {
		if isBlockingFailure(test) {
			blockingAfterMerge++
		} else {
			informingAfterMerge++
		}
	}
	if blockingAfterMerge != 2 {
		t.Errorf("expected 2 blocking after merge, got %d", blockingAfterMerge)
	}
	if informingAfterMerge != 2 {
		t.Errorf("expected 2 informing after merge, got %d", informingAfterMerge)
	}
}

// Duration policy: when an additional attempt takes >= 1.5 * aggressiveMaximumTestDuration
// (currently 6 minutes), further retries stop and the outcome is a duration-policy failure,
// regardless of whether the attempt passed.
func TestAggressiveRetryStrategy_DurationPolicy_ShortOriginalLongRetry(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3)

	shortOriginal := &testCase{
		name:     "test-short-then-long",
		duration: 30 * time.Second,
		failed:   true,
	}

	if maxRetries := strategy.GetMaxRetries(shortOriginal); maxRetries == 0 {
		t.Fatal("short original should be eligible for retries")
	}

	longRetry := &testCase{
		name:     "test-short-then-long",
		duration: 10 * time.Minute,
		success:  true,
	}

	attempts := []*testCase{shortOriginal, longRetry}

	if strategy.ShouldContinue(shortOriginal, attempts, 3) {
		t.Error("strategy should stop: additional attempt duration 10m exceeds cutoff 6m")
	}

	outcome := strategy.DecideOutcome(attempts)
	if outcome != RetryOutcomeDurationPolicyFail {
		t.Errorf("expected RetryOutcomeDurationPolicyFail, got %d", outcome)
	}
}

func TestAggressiveRetryStrategy_DurationPolicy_Boundary(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3)

	tests := []struct {
		name            string
		retryDuration   time.Duration
		retrySucceeded  bool
		expectContinue  bool
		expectedOutcome RetryOutcome
	}{
		{
			name:            "just_below_cutoff_continues",
			retryDuration:   aggressiveAdditionalAttemptDurationCutoff - time.Second,
			retrySucceeded:  false,
			expectContinue:  true,
			expectedOutcome: RetryOutcomeFlaky,
		},
		{
			name:            "exactly_at_cutoff_stops",
			retryDuration:   aggressiveAdditionalAttemptDurationCutoff,
			retrySucceeded:  false,
			expectContinue:  false,
			expectedOutcome: RetryOutcomeDurationPolicyFail,
		},
		{
			name:            "above_cutoff_stops",
			retryDuration:   aggressiveAdditionalAttemptDurationCutoff + time.Minute,
			retrySucceeded:  false,
			expectContinue:  false,
			expectedOutcome: RetryOutcomeDurationPolicyFail,
		},
		{
			name:            "slow_passing_retry_still_fails",
			retryDuration:   10 * time.Minute,
			retrySucceeded:  true,
			expectContinue:  false,
			expectedOutcome: RetryOutcomeDurationPolicyFail,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := &testCase{
				name:     "test-boundary",
				duration: 30 * time.Second,
				failed:   true,
			}
			retry := &testCase{
				name:     "test-boundary",
				duration: tt.retryDuration,
				failed:   !tt.retrySucceeded,
				success:  tt.retrySucceeded,
			}
			attempts := []*testCase{original, retry}

			shouldContinue := strategy.ShouldContinue(original, attempts, 3)
			if shouldContinue != tt.expectContinue {
				t.Errorf("ShouldContinue() = %v, want %v", shouldContinue, tt.expectContinue)
			}

			outcome := strategy.DecideOutcome(attempts)
			if outcome != tt.expectedOutcome {
				t.Errorf("DecideOutcome() = %d, want %d", outcome, tt.expectedOutcome)
			}
		})
	}
}

func TestAggressiveRetryStrategy_DurationPolicy_FlakeMarkedRetry(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3)

	original := &testCase{
		name:     "test-flake-slow",
		duration: 2 * time.Minute,
		failed:   true,
	}
	slowFlake := &testCase{
		name:     "test-flake-slow",
		duration: 10 * time.Minute,
		flake:    true,
	}

	attempts := []*testCase{original, slowFlake}

	if strategy.ShouldContinue(original, attempts, 3) {
		t.Error("strategy should stop even for flake-marked retries that exceed the cutoff")
	}

	outcome := strategy.DecideOutcome(attempts)
	if outcome != RetryOutcomeDurationPolicyFail {
		t.Errorf("expected RetryOutcomeDurationPolicyFail for slow flake, got %d", outcome)
	}
}

func TestAggressiveRetryStrategy_DurationPolicy_PreservesNormalBehaviorBelowCutoff(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3)

	original := &testCase{
		name:     "test-normal",
		duration: 30 * time.Second,
		failed:   true,
	}
	fastRetry1 := &testCase{
		name:     "test-normal",
		duration: 1 * time.Minute,
		success:  true,
	}
	fastRetry2 := &testCase{
		name:     "test-normal",
		duration: 1 * time.Minute,
		success:  true,
	}

	attempts := []*testCase{original, fastRetry1, fastRetry2}

	if !strategy.ShouldContinue(original, attempts, 4) {
		t.Error("strategy should continue: all retry durations are below the cutoff")
	}

	outcome := strategy.DecideOutcome(attempts)
	if outcome != RetryOutcomeFlaky {
		t.Errorf("expected RetryOutcomeFlaky for fast retries, got %d", outcome)
	}
}

func TestAggressiveRetryStrategy_DurationPolicy_OnlyChecksAdditionalAttempts(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3)

	// Original attempt is long (but under original eligibility limit), retries are fast
	original := &testCase{
		name:     "test-long-original",
		duration: 3 * time.Minute,
		failed:   true,
	}
	fastRetry := &testCase{
		name:     "test-long-original",
		duration: 1 * time.Minute,
		success:  true,
	}

	attempts := []*testCase{original, fastRetry}

	if !strategy.ShouldContinue(original, attempts, 3) {
		t.Error("strategy should continue: original duration is not checked by duration policy, only the eligibility gate")
	}

	outcome := strategy.DecideOutcome(attempts)
	if outcome != RetryOutcomeFlaky {
		t.Errorf("expected RetryOutcomeFlaky, got %d", outcome)
	}
}

func TestAggressiveRetryStrategy_DurationPolicy_NoSubsequentAttemptLaunched(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3)

	original := &testCase{
		name:     "test-one-slow-retry",
		duration: 30 * time.Second,
		failed:   true,
	}
	slowPassingRetry := &testCase{
		name:     "test-one-slow-retry",
		duration: 8 * time.Minute,
		success:  true,
	}

	attempts := []*testCase{original, slowPassingRetry}

	// ShouldContinue must return false so no third attempt is launched
	if strategy.ShouldContinue(original, attempts, 3) {
		t.Error("no subsequent attempt should be launched after a slow passing retry")
	}

	// DecideOutcome must return duration-policy failure
	outcome := strategy.DecideOutcome(attempts)
	if outcome != RetryOutcomeDurationPolicyFail {
		t.Errorf("expected RetryOutcomeDurationPolicyFail, got %d", outcome)
	}
}

func TestReplacedFailingFiltersByPointerNotName(t *testing.T) {
	dup1 := &testCase{name: "duplicate failure", failed: true}
	dup2 := &testCase{name: "duplicate failure", failed: true}
	other := &testCase{name: "other failure", failed: true}

	tests := []*testCase{dup1, dup2, other}
	failing := []*testCase{dup1, dup2, other}

	original := dup1
	rollup := &testCase{name: "duplicate failure", failed: true}
	replacedFailing := map[*testCase]bool{}

	for i, t := range tests {
		if t == original {
			replacedFailing[t] = true
			tests[i] = rollup
			break
		}
	}

	var filteredFailing []*testCase
	for _, t := range failing {
		if replacedFailing[t] {
			continue
		}
		filteredFailing = append(filteredFailing, t)
	}
	failing = filteredFailing
	failing = append(failing, rollup)

	if len(tests) != 3 {
		t.Errorf("expected tests=3, got %d", len(tests))
	}
	if len(failing) != 3 {
		t.Errorf("expected failing=3 (dup2 + other + rollup), got %d", len(failing))
	}

	failNames := map[string]int{}
	for _, f := range failing {
		failNames[f.name]++
	}
	if failNames["duplicate failure"] != 2 {
		t.Errorf("expected 2 'duplicate failure' entries in failing (unreplaced dup + rollup), got %d", failNames["duplicate failure"])
	}
	if failNames["other failure"] != 1 {
		t.Errorf("expected 1 'other failure' entry in failing, got %d", failNames["other failure"])
	}
}

func TestReplacedFailingSkipsPassingEntryWithSameName(t *testing.T) {
	passing := &testCase{name: "shared name", failed: false}
	failingTC := &testCase{name: "shared name", failed: true}
	other := &testCase{name: "other failure", failed: true}

	tests := []*testCase{passing, failingTC, other}
	failing := []*testCase{failingTC, other}

	original := failingTC
	rollup := &testCase{name: "shared name", failed: true}
	replacedFailing := map[*testCase]bool{}

	for i, t := range tests {
		if t == original {
			replacedFailing[t] = true
			tests[i] = rollup
			break
		}
	}

	var filteredFailing []*testCase
	for _, t := range failing {
		if replacedFailing[t] {
			continue
		}
		filteredFailing = append(filteredFailing, t)
	}
	failing = filteredFailing
	failing = append(failing, rollup)

	if len(tests) != 3 {
		t.Errorf("expected tests=3, got %d", len(tests))
	}
	if tests[0] != passing {
		t.Error("expected passing entry to remain untouched in tests")
	}
	if len(failing) != 2 {
		t.Errorf("expected failing=2 (other + rollup), got %d", len(failing))
	}
	for _, f := range failing {
		if f == failingTC {
			t.Error("original failing entry should have been removed from failing")
		}
	}
}

func TestFindDurationPolicyViolation_EmptyAndShortSlices(t *testing.T) {
	tests := []struct {
		name     string
		attempts []*testCase
	}{
		{name: "nil_slice", attempts: nil},
		{name: "empty_slice", attempts: []*testCase{}},
		{name: "single_attempt", attempts: []*testCase{{name: "t", duration: 10 * time.Minute, failed: true}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attemptNum, dur := findDurationPolicyViolation(tt.attempts)
			if attemptNum != 0 || dur != 0 {
				t.Errorf("expected (0, 0), got (%d, %s)", attemptNum, dur)
			}
		})
	}
}

func TestAggressiveRetryStrategy_EmptyAttempts(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3)
	original := &testCase{name: "test", failed: true, duration: time.Minute}

	shouldContinue := strategy.ShouldContinue(original, []*testCase{}, 1)
	if shouldContinue != true {
		t.Error("ShouldContinue with empty attempts should return true (no violation found)")
	}

	outcome := strategy.DecideOutcome([]*testCase{})
	if outcome != RetryOutcomeFlaky {
		t.Errorf("DecideOutcome with empty attempts should return RetryOutcomeFlaky (0 failures < threshold), got %d", outcome)
	}
}

func TestAggressiveRetryStrategy_DurationPolicy_ZeroDurationRetry(t *testing.T) {
	strategy := NewAggressiveRetryStrategy(10, 3)

	original := &testCase{
		name:     "test-zero-duration",
		duration: time.Minute,
		failed:   true,
	}
	zeroDurationRetry := &testCase{
		name:     "test-zero-duration",
		duration: 0,
		failed:   true,
	}

	attempts := []*testCase{original, zeroDurationRetry}

	if !strategy.ShouldContinue(original, attempts, 3) {
		t.Error("zero-duration retry should not trigger duration policy violation")
	}

	outcome := strategy.DecideOutcome(attempts)
	if outcome == RetryOutcomeDurationPolicyFail {
		t.Error("zero-duration retry should not produce a duration-policy failure")
	}
}

func TestPerformRetries_AllowlistedFlakeRecordsFailureAndPass(t *testing.T) {
	const (
		allowed    = "[sig-test] allowlisted flaky test"
		notAllowed = "[sig-test] test not on the allowlist"
	)
	tests := []struct {
		name             string
		retryPasses      bool
		wantFlaky        int
		wantFailing      []string
		wantAllowedCases []bool // whether each junit case for the allowlisted test is a failure, in order
	}{
		{
			name:             "retry_passes_reports_flake",
			retryPasses:      true,
			wantFlaky:        1,
			wantFailing:      []string{notAllowed},
			wantAllowedCases: []bool{true, false},
		},
		{
			name:             "retry_fails_reports_one_failure",
			retryPasses:      false,
			wantFlaky:        0,
			wantFailing:      []string{notAllowed, allowed},
			wantAllowedCases: []bool{true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// native mode passes the allowlist strategy even when --retry-strategy is aggressive;
			// the aggressive duration policy must not apply to its retries
			o := &GinkgoRunSuiteOptions{
				IOStreams:     genericclioptions.IOStreams{Out: io.Discard, ErrOut: io.Discard},
				RetryStrategy: NewAggressiveRetryStrategy(aggressiveMaxRetries, aggressiveMinFailureThreshold),
			}
			strategy := &RetryOnceStrategy{AllowedRetryTests: map[string]bool{allowed: true}}

			failedAllowed := &testCase{name: allowed, failed: true, testOutputBytes: []byte("fail [first attempt]")}
			failedNotAllowed := &testCase{name: notAllowed, failed: true, testOutputBytes: []byte("fail [no retry]")}
			passing := &testCase{name: "[sig-test] passing test", success: true}
			all := []*testCase{failedAllowed, failedNotAllowed, passing}

			var executed []string
			execute := func(_ context.Context, retries []*testCase) {
				for _, retry := range retries {
					executed = append(executed, retry.name)
					retry.duration = 2 * aggressiveAdditionalAttemptDurationCutoff
					if tt.retryPasses {
						retry.success = true
					} else {
						retry.failed = true
						retry.testOutputBytes = []byte("fail [second attempt]")
					}
				}
			}

			gotTests, gotFailing, gotFlaky := o.performRetries(context.Background(), all,
				[]*testCase{failedAllowed, failedNotAllowed}, strategy, execute)

			if len(executed) != 1 || executed[0] != allowed {
				t.Errorf("retried %v, want only %q", executed, allowed)
			}
			if gotFlaky != tt.wantFlaky {
				t.Errorf("flaky = %d, want %d", gotFlaky, tt.wantFlaky)
			}
			if got := testNames(gotFailing); !slices.Equal(got, tt.wantFailing) {
				t.Errorf("failing = %v, want %v", got, tt.wantFailing)
			}

			// every attempt must land in the one junit suite, where a failure plus a pass is a flake
			suite := generateJUnitTestSuiteResults("suite", time.Minute, gotTests)
			var allowedCases []bool
			for _, tc := range suite.TestCases {
				if tc.Name == allowed {
					allowedCases = append(allowedCases, tc.FailureOutput != nil)
				}
			}
			if !slices.Equal(allowedCases, tt.wantAllowedCases) {
				t.Errorf("junit cases for %q (failure?) = %v, want %v", allowed, allowedCases, tt.wantAllowedCases)
			}
		})
	}
}
