package nextgen

import (
	"testing"
	"time"
)

// TestDecidePromotion exercises the pure promotion logic that consumes Sippy
// data, so the lifecycle rules are verifiable without a cluster.
func TestDecidePromotion(t *testing.T) {
	tests := []struct {
		name        string
		stats       SippyTestStats
		wantPromote bool
		wantTo      LifecycleStage
	}{
		{
			name:        "candidate above active bar with enough runs promotes to active",
			stats:       SippyTestStats{CurrentStage: StageCandidate, PassRate: 0.96, Runs: 200},
			wantPromote: true,
			wantTo:      StageActive,
		},
		{
			name:        "candidate above bar but too few runs holds",
			stats:       SippyTestStats{CurrentStage: StageCandidate, PassRate: 0.99, Runs: 10},
			wantPromote: false,
		},
		{
			name:        "candidate below active bar holds",
			stats:       SippyTestStats{CurrentStage: StageCandidate, PassRate: 0.80, Runs: 500},
			wantPromote: false,
		},
		{
			name:        "active above stable bar promotes to stable",
			stats:       SippyTestStats{CurrentStage: StageActive, PassRate: 0.996, Runs: 500},
			wantPromote: true,
			wantTo:      StageStable,
		},
		{
			name:        "active below stable bar holds",
			stats:       SippyTestStats{CurrentStage: StageActive, PassRate: 0.98, Runs: 500},
			wantPromote: false,
		},
		{
			name:        "minimal is pinned and never promotes",
			stats:       SippyTestStats{CurrentStage: StageMinimal, PassRate: 1.0, Runs: 9000},
			wantPromote: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DecidePromotion(tc.stats)
			if got.Promote != tc.wantPromote {
				t.Fatalf("Promote = %v, want %v (reason: %s)", got.Promote, tc.wantPromote, got.Reason)
			}
			if tc.wantPromote && got.ToStage != tc.wantTo {
				t.Errorf("ToStage = %q, want %q", got.ToStage, tc.wantTo)
			}
		})
	}
}

// TestWithinShardTolerance verifies the ~10% shard-runtime balancing check that
// the agent uses to decide whether to rebalance shards.
func TestWithinShardTolerance(t *testing.T) {
	mean := 100 * time.Second
	tests := []struct {
		name  string
		shard time.Duration
		want  bool
	}{
		{"exactly on mean", 100 * time.Second, true},
		{"within +10%", 109 * time.Second, true},
		{"within -10%", 91 * time.Second, true},
		{"over +10%", 120 * time.Second, false},
		{"under -10%", 80 * time.Second, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := WithinShardTolerance(tc.shard, mean); got != tc.want {
				t.Errorf("WithinShardTolerance(%s, %s) = %v, want %v", tc.shard, mean, got, tc.want)
			}
		})
	}
}
