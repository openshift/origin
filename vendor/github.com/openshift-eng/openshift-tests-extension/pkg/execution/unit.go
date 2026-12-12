// Package execution schedules units of tests and runs them on a pool of workers. A unit is either a
// single test or the selected members of a group that must run together in one process. The package
// depends only on the standard library, so both OTE and origin can use it with their own test types.
package execution

import (
	"context"
	"slices"
)

// Requirements are the resources a unit reserves while it runs.
type Requirements struct {
	Conflicts   []string
	Taints      []string
	Tolerations []string
	Pools       map[string]int
}

// Unit is what the scheduler hands out: one test, or the selected members of a group.
type Unit[T any] struct {
	// Name is the display name and the input for sharding.
	Name string
	// Members is non-empty and in selection order.
	Members []T
	// Requirements are reserved for the lifetime of the unit.
	Requirements Requirements
}

// GroupBy partitions tests by key. Each group is placed at the position of its first member and keeps the
// selection order of its members. A test for which key returns false gets an entry of its own.
func GroupBy[T any, K comparable](tests []T, key func(T) (K, bool)) [][]T {
	var groups [][]T
	index := map[K]int{}
	for _, test := range tests {
		k, ok := key(test)
		if !ok {
			groups = append(groups, []T{test})
			continue
		}
		i, seen := index[k]
		if !seen {
			index[k] = len(groups)
			groups = append(groups, []T{test})
			continue
		}
		groups[i] = append(groups[i], test)
	}
	return groups
}

// MergeRequirements returns the requirements of members that run one after another in one process: the
// union of conflicts and taints, the intersection of tolerations (the unit may only run under a taint
// every member tolerates) and the maximum demand per pool.
//
// Callers must reject negative pool demands before merging, because a negative demand would disappear
// under another member's positive demand for the same pool.
func MergeRequirements(members []Requirements) Requirements {
	var merged Requirements
	for i, m := range members {
		merged.Conflicts = unionInto(merged.Conflicts, m.Conflicts)
		merged.Taints = unionInto(merged.Taints, m.Taints)
		if i == 0 {
			merged.Tolerations = unionInto(nil, m.Tolerations)
		} else {
			merged.Tolerations = slices.DeleteFunc(merged.Tolerations, func(t string) bool {
				return !slices.Contains(m.Tolerations, t)
			})
		}
		for pool, demand := range m.Pools {
			if merged.Pools == nil {
				merged.Pools = map[string]int{}
			}
			if cur, ok := merged.Pools[pool]; !ok || demand > cur {
				merged.Pools[pool] = demand
			}
		}
	}
	return merged
}

func unionInto(dst, src []string) []string {
	for _, s := range src {
		if !slices.Contains(dst, s) {
			dst = append(dst, s)
		}
	}
	return dst
}

// Scheduler hands out units whose requirements are satisfied.
type Scheduler[T any] interface {
	// Next blocks until a unit can run and reserves its requirements. It returns false when the queue is
	// drained or ctx is cancelled.
	Next(ctx context.Context) (*Unit[T], bool)
	// Done releases what Next reserved for the unit.
	Done(*Unit[T])
}

// Run starts workers goroutines, each taking units from the scheduler and passing them to runUnit until the
// scheduler has no more. It returns when all workers have finished. Units not dispatched because ctx was
// cancelled are not run.
func Run[T any](ctx context.Context, scheduler Scheduler[T], workers int, runUnit func(context.Context, *Unit[T])) {
	if workers < 1 {
		panic("execution.Run requires at least one worker")
	}
	done := make(chan struct{}, workers)
	for range workers {
		go func() {
			defer func() { done <- struct{}{} }()
			for {
				unit, ok := scheduler.Next(ctx)
				if !ok {
					return
				}
				func() {
					defer scheduler.Done(unit)
					runUnit(ctx, unit)
				}()
			}
		}()
	}
	for range workers {
		<-done
	}
}
