package extensiontests

import (
	"context"
	"fmt"
	"maps"
	"os"
	"sync"

	"github.com/openshift-eng/openshift-tests-extension/pkg/execution"
)

// SchedulerOption configures optional scheduler behavior.
type SchedulerOption func(*testScheduler)

// WithResourcePoolCapacity configures named resource pools with finite capacity.
// The scheduler will only dispatch a test when all of its declared pool demands
// can be satisfied by currently available capacity.
func WithResourcePoolCapacity(pools map[string]int) SchedulerOption {
	return func(ts *testScheduler) {
		ts.poolCapacity = maps.Clone(pools)
	}
}

// WithSchedulerAccessor registers a callback that receives the Scheduler during
// construction, before NewScheduler returns. This allows callers that don't
// directly create the scheduler (e.g., code invoking Run()) to store a reference
// for external observability. The Scheduler is fully initialized when the callback
// fires; type-assert to SchedulerDiagnostics to access GetSnapshot.
func WithSchedulerAccessor(fn func(Scheduler)) SchedulerOption {
	return func(ts *testScheduler) {
		ts.accessor = fn
	}
}

// SchedulerSnapshot is a point-in-time view of scheduler state for diagnostics.
type SchedulerSnapshot struct {
	QueueLength             int
	QueueFront              string
	QueueFrontResourcePools map[string]int
	ResourcePoolCapacity    map[string]int
	ResourcePoolAvailable   map[string]int
	ActiveCount             int
}

// Scheduler defines the interface for test scheduling.
// It manages scheduling based on isolation requirements (conflicts, taints, tolerations)
// and optional named resource pool capacity.
//
// Callers must follow a get-once, complete-once protocol: every non-nil spec returned by
// GetNextTestToRun must eventually be passed to MarkTestComplete exactly once, including
// when test execution panics. NewScheduler rejects duplicate spec pointers because a
// pointer cannot identify two concurrent executions independently.
//
// When Run dispatches ordered groups, the scheduler behind a SchedulerAccessor hands out units: the
// first selected member identifies the whole reservation in this get/complete pair, and queue length and
// active count in GetSnapshot are measured in units.
type Scheduler interface {
	// GetNextTestToRun blocks until a test is available, then returns it.
	// Returns nil when all tests have been distributed (queue is empty) or context is cancelled.
	// When a test is returned, it is atomically removed from queue and marked as running.
	// This method can be safely called from multiple goroutines concurrently.
	GetNextTestToRun(ctx context.Context) *ExtensionTestSpec

	// MarkTestComplete marks a test as complete, releasing the conflicts, taints, and
	// pool reservations captured when GetNextTestToRun dispatched the spec. Later
	// mutation of the spec (for example by a BeforeSpawn hook) does not change what is
	// released. This may unblock other tests that were waiting.
	// This method can be safely called from multiple goroutines concurrently.
	MarkTestComplete(spec *ExtensionTestSpec)
}

// SchedulerDiagnostics provides observability into scheduler state.
// The testScheduler implements this interface; callers can type-assert to access it.
type SchedulerDiagnostics interface {
	// GetSnapshot returns a point-in-time view of the scheduler's internal state
	// for diagnostics and external observability (e.g., stall detection).
	GetSnapshot() SchedulerSnapshot
}

// testScheduler adapts execution.ResourceScheduler to the public Scheduler interface. A unit is a single
// spec, or the selected members of an ordered group when Run plans groups.
type testScheduler struct {
	units        *execution.ResourceScheduler[*ExtensionTestSpec]
	poolCapacity map[string]int // nil if no pools configured
	accessor     func(Scheduler)

	mu         sync.Mutex
	dispatched map[*ExtensionTestSpec]*execution.Unit[*ExtensionTestSpec] // first member -> unit, for the legacy pair
}

// validateSpecs rejects nil specs and duplicate spec pointers. A pointer identifies one execution of a
// spec, so it can't be used twice in one run.
func validateSpecs(tests []*ExtensionTestSpec) error {
	seen := make(map[*ExtensionTestSpec]struct{}, len(tests))
	for _, test := range tests {
		if test == nil {
			return fmt.Errorf("test spec must not be nil")
		}
		if _, exists := seen[test]; exists {
			return fmt.Errorf("test %q uses the same spec pointer more than once", test.Name)
		}
		seen[test] = struct{}{}
	}
	return nil
}

// NewScheduler creates a test scheduler. It accepts tests in any order and schedules
// them based on isolation requirements (conflicts, taints, tolerations) and optional
// pool capacity constraints. When pool capacity is configured via WithResourcePoolCapacity,
// the constructor validates that no test demands more than the total pool capacity,
// references only defined pools, and has non-negative demand. Nil specs and duplicate
// spec pointers are rejected. Every spec is scheduled on its own.
func NewScheduler(tests []*ExtensionTestSpec, opts ...SchedulerOption) (Scheduler, error) {
	s, err := newScheduler(tests, false, opts...)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// newScheduler validates the specs and their pool demands, and queues them as units: one per spec, or with
// grouped one per ordered group (with two or more selected members) or per other spec.
func newScheduler(tests []*ExtensionTestSpec, grouped bool, opts ...SchedulerOption) (*testScheduler, error) {
	if err := validateSpecs(tests); err != nil {
		return nil, err
	}

	ts := &testScheduler{dispatched: map[*ExtensionTestSpec]*execution.Unit[*ExtensionTestSpec]{}}
	for _, opt := range opts {
		opt(ts)
	}

	// Validate each spec before merging: a negative demand would disappear under another member's
	// positive demand for the same pool.
	if ts.poolCapacity != nil {
		for pool, capacity := range ts.poolCapacity {
			if capacity < 0 {
				return nil, fmt.Errorf("pool %q has negative capacity (%d)", pool, capacity)
			}
		}
		for _, t := range tests {
			for pool, demand := range t.Resources.ResourcePools {
				if demand < 0 {
					return nil, fmt.Errorf("test %q has negative demand (%d) for pool %q", t.Name, demand, pool)
				}
				if demand == 0 {
					fmt.Fprintf(os.Stderr, "[scheduler] WARNING: test %q declares zero demand for pool %q (likely misconfiguration)\n", t.Name, pool)
				}
				poolCap, ok := ts.poolCapacity[pool]
				if !ok {
					return nil, fmt.Errorf("test %q declares pool %q but no capacity defined for it", t.Name, pool)
				}
				if demand > poolCap {
					return nil, fmt.Errorf("test %q demands %d units of pool %q but total capacity is %d",
						t.Name, demand, pool, poolCap)
				}
			}
		}
	} else {
		for _, t := range tests {
			if len(t.Resources.ResourcePools) > 0 {
				fmt.Fprintf(os.Stderr, "[scheduler] WARNING: test %q declares resource pool demands but no pool capacity is configured\n", t.Name)
				break
			}
		}
	}

	units := planUnits(tests, grouped)
	for _, u := range units {
		if len(u.Members) > 1 {
			if _, err := ExtensionTestSpecs(u.Members).RequireGroup(); err != nil {
				return nil, err
			}
		}
	}
	rs, err := execution.NewResourceScheduler(units, ts.poolCapacity)
	if err != nil {
		return nil, err
	}
	ts.units = rs

	if ts.accessor != nil {
		ts.accessor(ts)
	}

	return ts, nil
}

// planUnits turns specs into units in selection order. With grouped, the specs that share a Group
// become one unit; without it, or for a group with one selected member, every spec is a unit of its own.
func planUnits(specs []*ExtensionTestSpec, grouped bool) []*execution.Unit[*ExtensionTestSpec] {
	var partitions [][]*ExtensionTestSpec
	if grouped {
		partitions = execution.GroupBy(specs, func(s *ExtensionTestSpec) (*Group, bool) { return s.Group, s.Group != nil })
	} else {
		for _, s := range specs {
			partitions = append(partitions, []*ExtensionTestSpec{s})
		}
	}

	units := make([]*execution.Unit[*ExtensionTestSpec], 0, len(partitions))
	for _, members := range partitions {
		name := members[0].Name
		if len(members) > 1 {
			name = members[0].Group.Name
		}
		reqs := make([]execution.Requirements, len(members))
		for i, m := range members {
			reqs[i] = execution.Requirements{
				Conflicts:   m.Resources.Isolation.Conflict,
				Taints:      m.Resources.Isolation.Taint,
				Tolerations: m.Resources.Isolation.Toleration,
				Pools:       m.Resources.ResourcePools,
			}
		}
		units = append(units, &execution.Unit[*ExtensionTestSpec]{
			Name:         name,
			Members:      members,
			Requirements: execution.MergeRequirements(reqs),
		})
	}
	return units
}

// GetSnapshot returns a point-in-time snapshot of the scheduler's internal state.
func (ts *testScheduler) GetSnapshot() SchedulerSnapshot {
	snap := ts.units.Snapshot()
	return SchedulerSnapshot{
		QueueLength:             snap.QueueLength,
		QueueFront:              snap.QueueFront,
		QueueFrontResourcePools: snap.QueueFrontPools,
		ResourcePoolCapacity:    snap.PoolCapacity,
		ResourcePoolAvailable:   snap.PoolAvailable,
		ActiveCount:             snap.ActiveCount,
	}
}

// GetNextTestToRun blocks until a test is available to run, or returns nil
// if all tests have been distributed or the context is cancelled.
// When a test is returned, it is atomically removed from queue and marked as running.
func (ts *testScheduler) GetNextTestToRun(ctx context.Context) *ExtensionTestSpec {
	unit, ok := ts.units.Next(ctx)
	if !ok {
		return nil
	}
	first := unit.Members[0]
	ts.mu.Lock()
	ts.dispatched[first] = unit
	ts.mu.Unlock()
	return first
}

// MarkTestComplete releases the conflicts, taints, and pool units reserved when the spec
// was dispatched, then signals waiting workers. Cleanup uses the dispatch-time snapshot,
// not the spec's current Isolation/ResourcePools.
func (ts *testScheduler) MarkTestComplete(spec *ExtensionTestSpec) {
	ts.mu.Lock()
	unit := ts.dispatched[spec]
	delete(ts.dispatched, spec)
	ts.mu.Unlock()

	// A spec that was never dispatched, or is already completed, only wakes the waiting workers.
	ts.units.Done(unit)
}
