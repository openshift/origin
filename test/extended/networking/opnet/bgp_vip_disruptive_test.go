package opnet

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBGPVIPDay2CleanupPlan(t *testing.T) {
	nonCoexistence := bgpVIPDay2CleanupPlanFor(false)
	if nonCoexistence.VIPRestoreTimeout != 0 {
		t.Fatalf("lanes without MetalLB: VIP restore timeout = %s, want 0 so the step keeps the full cleanup deadline", nonCoexistence.VIPRestoreTimeout)
	}

	coexistence := bgpVIPDay2CleanupPlanFor(true)
	if coexistence.VIPRestoreTimeout <= 0 {
		t.Fatalf("coexistence: VIP restore timeout = %s, want a bounded budget", coexistence.VIPRestoreTimeout)
	}
	reserved := coexistence.PeerRemoveBudget + coexistence.PeerRestoreBudget
	if reserved < 4*time.Minute {
		t.Fatalf("coexistence: peer recovery reserve = %s, want at least 4m", reserved)
	}
	total := 2*coexistence.ProbeBudget + coexistence.VIPRestoreTimeout + reserved
	if total > bgpVIPDisruptiveCleanupTimeout {
		t.Fatalf("coexistence: cleanup budgets total %s, exceeds the %s cleanup deadline", total, bgpVIPDisruptiveCleanupTimeout)
	}
}

func TestBGPVIPDay2CleanupStepsPreserveTheOriginalVIPBudgetWithoutMetalLB(t *testing.T) {
	plan := bgpVIPDay2CleanupPlanFor(false)
	var probe *bgpVIPProbe
	steps := bgpVIPDay2CleanupSteps(plan, false, &probe, &probe, nil, func(context.Context) error { return nil }, nil)
	if len(steps) != 3 {
		t.Fatalf("got %d steps, want the two probe stops and the VIP restore", len(steps))
	}
	if vip := steps[2]; vip.Timeout != 0 {
		t.Fatalf("VIP restore timeout = %s, want 0 so it keeps the full cleanup deadline", vip.Timeout)
	}
}

func TestBGPVIPDay2CleanupStepsReservePeerRecoveryInCoexistence(t *testing.T) {
	plan := bgpVIPDay2CleanupPlanFor(true)
	var probe *bgpVIPProbe
	steps := bgpVIPDay2CleanupSteps(plan, true, &probe, &probe, func(context.Context) error { return nil }, func(context.Context) error { return nil }, func(context.Context) error { return nil })
	if len(steps) != 5 {
		t.Fatalf("got %d steps, want two probe stops, peer removal, VIP restore, and peer restore", len(steps))
	}
	byName := map[string]bgpVIPCleanupStep{}
	for _, step := range steps {
		byName[step.Name] = step
	}
	vip, ok := byName["restore the original BGPVIPConfig spec and timers"]
	if !ok {
		t.Fatal("the VIP restore step is missing")
	}
	if vip.Timeout != bgpVIPDay2CleanupVIPRestoreBudget {
		t.Fatalf("VIP restore timeout = %s, want %s", vip.Timeout, bgpVIPDay2CleanupVIPRestoreBudget)
	}
	if vip.Timeout >= bgpVIPDisruptiveCleanupTimeout {
		t.Fatalf("VIP restore timeout = %s, want less than the %s cleanup deadline", vip.Timeout, bgpVIPDisruptiveCleanupTimeout)
	}
	remove, ok := byName["remove the MetalLB peers and wait for both generated definitions to clear"]
	if !ok {
		t.Fatal("the peer removal step is missing")
	}
	if remove.Timeout != plan.PeerRemoveBudget {
		t.Fatalf("peer removal timeout = %s, want %s", remove.Timeout, plan.PeerRemoveBudget)
	}
	restore, ok := byName["restore the original MetalLB peers and the shared-session routes"]
	if !ok {
		t.Fatal("the peer restore step is missing")
	}
	if restore.Timeout != plan.PeerRestoreBudget {
		t.Fatalf("peer restore timeout = %s, want %s", restore.Timeout, plan.PeerRestoreBudget)
	}
}

// TestBGPVIPDay2CleanupRecoversPeersAfterASlowVIPRestore exercises the late
// cleanup path: the VIP restore consumes its whole budget, and the peer
// recovery still runs with the budget reserved for it.
func TestBGPVIPDay2CleanupRecoversPeersAfterASlowVIPRestore(t *testing.T) {
	plan := bgpVIPDay2CleanupPlan{
		ProbeBudget:       time.Millisecond,
		VIPRestoreTimeout: 20 * time.Millisecond,
		PeerRemoveBudget:  10 * time.Millisecond,
		PeerRestoreBudget: 50 * time.Millisecond,
	}
	var probe *bgpVIPProbe
	peerRestored := false
	steps := bgpVIPDay2CleanupSteps(plan, true, &probe, &probe,
		func(context.Context) error { return nil },
		func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
		func(context.Context) error {
			peerRestored = true
			return nil
		})
	err := runBGPVIPCleanup(context.Background(), steps)
	if err == nil {
		t.Fatal("a VIP restore that hit its deadline was not reported")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want the VIP restore deadline error", err)
	}
	if !peerRestored {
		t.Fatal("peer recovery was skipped after the slow VIP restore")
	}
}

// TestBGPVIPDay2CleanupRecoversPeersAfterAFailedVIPRestore exercises the
// partial cleanup path: the VIP restore fails, and the peer recovery still
// runs and the failure is surfaced.
func TestBGPVIPDay2CleanupRecoversPeersAfterAFailedVIPRestore(t *testing.T) {
	plan := bgpVIPDay2CleanupPlan{
		ProbeBudget:       time.Millisecond,
		VIPRestoreTimeout: 10 * time.Millisecond,
		PeerRemoveBudget:  10 * time.Millisecond,
		PeerRestoreBudget: 10 * time.Millisecond,
	}
	var probe *bgpVIPProbe
	vipErr := errors.New("injected VIP restore failure")
	peerRestored := false
	steps := bgpVIPDay2CleanupSteps(plan, true, &probe, &probe,
		func(context.Context) error { return nil },
		func(context.Context) error { return vipErr },
		func(context.Context) error {
			peerRestored = true
			return nil
		})
	err := runBGPVIPCleanup(context.Background(), steps)
	if !errors.Is(err, vipErr) {
		t.Fatalf("got %v, want the injected VIP restore failure", err)
	}
	if !peerRestored {
		t.Fatal("peer recovery was skipped after a failed VIP restore")
	}
}
