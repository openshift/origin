package execution

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
)

// Snapshot is a point-in-time view of a ResourceScheduler for diagnostics. Lengths and counts are in units.
type Snapshot struct {
	QueueLength     int
	QueueFront      string
	QueueFrontPools map[string]int
	PoolCapacity    map[string]int
	PoolAvailable   map[string]int
	ActiveCount     int
}

// reservation is what a unit held when it was dispatched. Done releases this snapshot rather than the live
// unit, so changes made to the unit while it runs cannot strand queued units.
type reservation struct {
	conflicts []string
	taints    []string
	pools     map[string]int
}

// ResourceScheduler is a first-fit Scheduler. It dispatches the first queued unit that has no conflict with a
// running unit, tolerates every active taint and fits in the free capacity of its resource pools.
type ResourceScheduler[T any] struct {
	mu            sync.Mutex
	cond          *sync.Cond
	queue         []*Unit[T]
	running       map[string]int // conflicts held by dispatched units
	taints        map[string]int // taints applied by dispatched units
	poolCapacity  map[string]int // nil when no pools are configured
	poolAvailable map[string]int
	reservations  map[*Unit[T]]reservation
	active        int
}

// NewResourceScheduler queues the units in order. With a non-nil pools map every pool demand must name a
// configured pool and fit in its capacity. Each unit pointer can be queued once.
func NewResourceScheduler[T any](units []*Unit[T], pools map[string]int) (*ResourceScheduler[T], error) {
	seen := make(map[*Unit[T]]struct{}, len(units))
	for _, u := range units {
		if u == nil || len(u.Members) == 0 {
			return nil, fmt.Errorf("a unit must have at least one member")
		}
		if _, dup := seen[u]; dup {
			return nil, fmt.Errorf("unit %q is queued more than once", u.Name)
		}
		seen[u] = struct{}{}
	}
	if pools != nil {
		for pool, capacity := range pools {
			if capacity < 0 {
				return nil, fmt.Errorf("pool %q has negative capacity (%d)", pool, capacity)
			}
		}
		for _, u := range units {
			if err := ValidatePools(fmt.Sprintf("unit %q", u.Name), u.Requirements.Pools, pools); err != nil {
				return nil, err
			}
		}
	}

	s := &ResourceScheduler[T]{
		queue:        slices.Clone(units),
		running:      map[string]int{},
		taints:       map[string]int{},
		reservations: map[*Unit[T]]reservation{},
	}
	s.cond = sync.NewCond(&s.mu)
	if pools != nil {
		s.poolCapacity = maps.Clone(pools)
		s.poolAvailable = maps.Clone(pools)
	}
	return s, nil
}

// ValidatePools checks the pool demands of one test or unit against the configured capacities: every demand
// must be non-negative, name a configured pool and fit in its capacity. owner names the test or unit in
// errors, for example `test "x"`. Validate each test before merging requirements: a negative demand would
// disappear under another member's positive demand for the same pool.
func ValidatePools(owner string, demands, capacity map[string]int) error {
	for _, pool := range slices.Sorted(maps.Keys(demands)) {
		demand := demands[pool]
		poolCapacity, ok := capacity[pool]
		switch {
		case demand < 0:
			return fmt.Errorf("%s has negative demand (%d) for pool %q", owner, demand, pool)
		case !ok:
			return fmt.Errorf("%s declares pool %q but no capacity defined for it", owner, pool)
		case demand > poolCapacity:
			return fmt.Errorf("%s demands %d units of pool %q but total capacity is %d", owner, demand, pool, poolCapacity)
		}
	}
	return nil
}

// Snapshot returns the current state of the scheduler.
func (s *ResourceScheduler[T]) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	snap := Snapshot{QueueLength: len(s.queue), ActiveCount: s.active}
	if len(s.queue) > 0 {
		snap.QueueFront = s.queue[0].Name
		snap.QueueFrontPools = maps.Clone(s.queue[0].Requirements.Pools)
	}
	if s.poolCapacity != nil {
		snap.PoolCapacity = maps.Clone(s.poolCapacity)
		snap.PoolAvailable = maps.Clone(s.poolAvailable)
	}
	return snap
}

// Next implements Scheduler.
func (s *ResourceScheduler[T]) Next(ctx context.Context) (*Unit[T], bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Wake up when ctx is cancelled while waiting for a state change.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			s.cond.Broadcast()
			s.mu.Unlock()
		case <-stop:
		}
	}()

	for {
		if ctx.Err() != nil || len(s.queue) == 0 {
			return nil, false
		}
		for i, u := range s.queue {
			if !s.runnable(u) {
				continue
			}
			s.reserve(u)
			s.queue = slices.Delete(s.queue, i, i+1)
			return u, true
		}
		s.cond.Wait()
	}
}

func (s *ResourceScheduler[T]) runnable(u *Unit[T]) bool {
	for _, c := range u.Requirements.Conflicts {
		if s.running[c] > 0 {
			return false
		}
	}
	for taint, count := range s.taints {
		if count > 0 && !slices.Contains(u.Requirements.Tolerations, taint) {
			return false
		}
	}
	if s.poolCapacity != nil {
		for pool, demand := range u.Requirements.Pools {
			if s.poolAvailable[pool] < demand {
				return false
			}
		}
	}
	return true
}

func (s *ResourceScheduler[T]) reserve(u *Unit[T]) {
	for _, c := range u.Requirements.Conflicts {
		s.running[c]++
	}
	for _, t := range u.Requirements.Taints {
		s.taints[t]++
	}
	if s.poolCapacity != nil {
		for pool, demand := range u.Requirements.Pools {
			before := s.poolAvailable[pool]
			s.poolAvailable[pool] -= demand
			fmt.Fprintf(os.Stderr, "[scheduler] dispatch %s (pool %s: %d->%d/%d available)\n",
				u.Name, pool, before, s.poolAvailable[pool], s.poolCapacity[pool])
		}
	}
	s.reservations[u] = reservation{
		conflicts: slices.Clone(u.Requirements.Conflicts),
		taints:    slices.Clone(u.Requirements.Taints),
		pools:     maps.Clone(u.Requirements.Pools),
	}
	s.active++
}

// Done implements Scheduler. Releasing a unit that is not dispatched is a no-op apart from waking waiters.
func (s *ResourceScheduler[T]) Done(u *Unit[T]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.cond.Broadcast()

	r, ok := s.reservations[u]
	if !ok {
		return
	}
	delete(s.reservations, u)

	for _, c := range r.conflicts {
		if s.running[c]--; s.running[c] <= 0 {
			delete(s.running, c)
		}
	}
	for _, t := range r.taints {
		if s.taints[t]--; s.taints[t] <= 0 {
			delete(s.taints, t)
		}
	}
	if s.poolCapacity != nil {
		for pool, demand := range r.pools {
			before := s.poolAvailable[pool]
			s.poolAvailable[pool] = min(before+demand, s.poolCapacity[pool])
			fmt.Fprintf(os.Stderr, "[scheduler] complete %s (pool %s: %d->%d/%d available)\n",
				u.Name, pool, before, s.poolAvailable[pool], s.poolCapacity[pool])
		}
	}
	if s.active > 0 {
		s.active--
	}
}
