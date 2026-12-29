package nextgen

import (
	"fmt"
	"time"
)

// This file is the STUB for the data the Next Generation Test Suites enhancement
// (openshift/enhancements#2080) expects to read from Sippy.
//
// In the real design, a scheduled Prow "promotion agent" queries Sippy for each
// test's recent pass rate and runtime, then:
//   - promotes a test candidate -> active -> stable when its pass rate clears a
//     threshold over a large enough sample, and
//   - rebalances shards so each shard's total runtime stays within ~10% of the
//     others.
//
// Everything below is hard-coded sample data plus the pure decision logic that
// would consume real Sippy responses. Replace stubSippyClient with a real client
// against the Sippy API (sippy.dptools.openshift.org) and the rest stays as-is.

// LifecycleStage is one of the ordered next-gen suite stages a test moves through.
type LifecycleStage string

const (
	StageCandidate LifecycleStage = "candidate"
	StageActive    LifecycleStage = "active"
	StageStable    LifecycleStage = "stable"
	// StageMinimal is special: minimal tests are core GA functionality and are
	// pinned there, never auto-promoted.
	StageMinimal LifecycleStage = "minimal"
)

// Promotion thresholds, taken from the enhancement.
const (
	// activePromotionPassRate gates candidate -> active (the "informing" bar).
	activePromotionPassRate = 0.95
	// stablePromotionPassRate gates active -> stable (the "blocking" bar, 99.5%).
	stablePromotionPassRate = 0.995
	// minRunsForPromotion is the minimum Sippy sample size before any promotion
	// is trusted.
	minRunsForPromotion = 100
	// shardRuntimeTolerance is the allowed per-shard runtime variance (~10%).
	shardRuntimeTolerance = 0.10
)

// SippyTestStats is the subset of Sippy data the lifecycle logic needs.
type SippyTestStats struct {
	TestName       string
	CurrentStage   LifecycleStage
	Shard          string        // e.g. "openshift/conformance/parallel/active-02"
	PassRate       float64       // 0.0..1.0 over the sample window
	Runs           int           // sample size behind PassRate
	AverageRuntime time.Duration // mean wall-clock per run
}

// SippyClient abstracts the Sippy query so the lifecycle logic can be unit
// tested and so a real HTTP implementation can be dropped in later.
type SippyClient interface {
	StatsForTest(testName string) (SippyTestStats, bool)
}

// stubSippyClient is hard-coded sample data. TODO: replace with a real Sippy API
// client; the method signature is all the rest of the code depends on.
type stubSippyClient struct {
	data map[string]SippyTestStats
}

// newStubSippyClient returns a SippyClient preloaded with representative numbers
// for the demo tests: one candidate ready to promote, one active not yet stable,
// and one minimal (pinned).
func newStubSippyClient() SippyClient {
	return &stubSippyClient{data: map[string]SippyTestStats{
		candidateTestName: {
			TestName:       candidateTestName,
			CurrentStage:   StageCandidate,
			Shard:          "openshift/conformance/parallel/candidate-01",
			PassRate:       0.991, // clears the 0.95 active bar, not yet the 0.995 stable bar
			Runs:           420,
			AverageRuntime: 32 * time.Second,
		},
		activeTestName: {
			TestName:       activeTestName,
			CurrentStage:   StageActive,
			Shard:          "openshift/conformance/parallel/active-02",
			PassRate:       0.9972, // clears the 0.995 stable bar
			Runs:           1337,
			AverageRuntime: 88 * time.Second,
		},
		minimalTestName: {
			TestName:       minimalTestName,
			CurrentStage:   StageMinimal,
			Shard:          "openshift/conformance/parallel/minimal",
			PassRate:       0.9999,
			Runs:           9001,
			AverageRuntime: 4 * time.Second,
		},
	}}
}

func (c *stubSippyClient) StatsForTest(testName string) (SippyTestStats, bool) {
	s, ok := c.data[testName]
	return s, ok
}

// PromotionDecision is the recommendation the agent would act on.
type PromotionDecision struct {
	Promote   bool
	FromStage LifecycleStage
	ToStage   LifecycleStage
	Reason    string
}

// DecidePromotion applies the enhancement's promotion rules to one test's Sippy
// stats. It is pure (no I/O), so it is directly unit testable.
func DecidePromotion(s SippyTestStats) PromotionDecision {
	switch s.CurrentStage {
	case StageMinimal:
		return PromotionDecision{Reason: "minimal is core GA functionality; pinned, never auto-promoted"}

	case StageCandidate:
		if s.Runs < minRunsForPromotion {
			return PromotionDecision{FromStage: StageCandidate, Reason: fmt.Sprintf(
				"insufficient sample: %d runs < %d required", s.Runs, minRunsForPromotion)}
		}
		if s.PassRate >= activePromotionPassRate {
			return PromotionDecision{
				Promote: true, FromStage: StageCandidate, ToStage: StageActive,
				Reason: fmt.Sprintf("pass rate %.2f%% >= %.2f%% over %d runs",
					s.PassRate*100, activePromotionPassRate*100, s.Runs),
			}
		}
		return PromotionDecision{FromStage: StageCandidate, Reason: fmt.Sprintf(
			"pass rate %.2f%% < %.2f%% active bar", s.PassRate*100, activePromotionPassRate*100)}

	case StageActive:
		if s.Runs < minRunsForPromotion {
			return PromotionDecision{FromStage: StageActive, Reason: fmt.Sprintf(
				"insufficient sample: %d runs < %d required", s.Runs, minRunsForPromotion)}
		}
		if s.PassRate >= stablePromotionPassRate {
			return PromotionDecision{
				Promote: true, FromStage: StageActive, ToStage: StageStable,
				Reason: fmt.Sprintf("pass rate %.4f%% >= %.2f%% stable bar over %d runs",
					s.PassRate*100, stablePromotionPassRate*100, s.Runs),
			}
		}
		return PromotionDecision{FromStage: StageActive, Reason: fmt.Sprintf(
			"pass rate %.4f%% < %.2f%% stable bar", s.PassRate*100, stablePromotionPassRate*100)}

	default: // StageStable or unknown
		return PromotionDecision{FromStage: s.CurrentStage, Reason: "already at terminal stage"}
	}
}

// WithinShardTolerance reports whether a shard whose total runtime is shardTotal
// stays within shardRuntimeTolerance of the mean shard runtime. The agent uses
// this to decide whether shards need rebalancing.
func WithinShardTolerance(shardTotal, meanShardTotal time.Duration) bool {
	if meanShardTotal <= 0 {
		return true
	}
	drift := float64(shardTotal-meanShardTotal) / float64(meanShardTotal)
	if drift < 0 {
		drift = -drift
	}
	return drift <= shardRuntimeTolerance
}
