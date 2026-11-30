package extensiontests

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"
)

// defaultGroupMemberTimeout is used for group members that don't set a Timeout, matching the
// default used for single spawned specs.
const defaultGroupMemberTimeout = 90 * time.Minute

// runUnit is one schedulable item: either a single spec or an ordered group of specs that must run
// together. For groups, spec is a synthetic spec carrying the merged scheduling information.
type runUnit struct {
	spec    *ExtensionTestSpec
	members []*ExtensionTestSpec // nil unless this unit is an ordered group
}

func (u *runUnit) isGroup() bool { return len(u.members) > 0 }

// partitionIntoUnits groups specs that share an OrderedGroup.ID into a single unit each, preserving the
// order in which units (and members within a unit) first appear. A group with a single requested member
// is treated as a plain spec, so it behaves exactly like any other spec.
func partitionIntoUnits(specs ExtensionTestSpecs) []*runUnit {
	var units []*runUnit
	byGroup := map[string]*runUnit{}
	for _, spec := range specs {
		if spec.OrderedGroup == nil || spec.OrderedGroup.ID == "" {
			units = append(units, &runUnit{spec: spec})
			continue
		}
		unit, ok := byGroup[spec.OrderedGroup.ID]
		if !ok {
			unit = &runUnit{}
			byGroup[spec.OrderedGroup.ID] = unit
			units = append(units, unit)
		}
		unit.members = append(unit.members, spec)
	}

	for _, unit := range units {
		switch len(unit.members) {
		case 0:
			// plain spec
		case 1:
			unit.spec, unit.members = unit.members[0], nil
		default:
			unit.spec = syntheticGroupSpec(unit.members)
		}
	}
	return units
}

// syntheticGroupSpec builds the spec the scheduler sees for a group. Members run sequentially, so
// isolation requirements are the union of the members', and pool demand is the maximum.
func syntheticGroupSpec(members []*ExtensionTestSpec) *ExtensionTestSpec {
	first := members[0]
	group := &ExtensionTestSpec{
		Name:      first.OrderedGroup.Name,
		Lifecycle: first.Lifecycle,
		Source:    first.Source,
	}
	union := func(dst *[]string, src []string) {
		for _, v := range src {
			if !slices.Contains(*dst, v) {
				*dst = append(*dst, v)
			}
		}
	}
	for _, m := range members {
		iso := m.Resources.Isolation
		if group.Resources.Isolation.Mode == "" {
			group.Resources.Isolation.Mode = iso.Mode
		}
		union(&group.Resources.Isolation.Conflict, iso.Conflict)
		union(&group.Resources.Isolation.Taint, iso.Taint)
		union(&group.Resources.Isolation.Toleration, iso.Toleration)
		for pool, demand := range m.Resources.ResourcePools {
			if group.Resources.ResourcePools == nil {
				group.Resources.ResourcePools = map[string]int{}
			}
			group.Resources.ResourcePools[pool] = max(group.Resources.ResourcePools[pool], demand)
		}
	}
	return group
}

// groupTimeout is the sum of the members' effective timeouts.
func groupTimeout(members []*ExtensionTestSpec) time.Duration {
	var total time.Duration
	for _, m := range members {
		if m.Timeout > 0 {
			total += m.Timeout
		} else {
			total += defaultGroupMemberTimeout
		}
	}
	return total
}

// runGroup executes all members of a group together and returns exactly one result per member, in member
// order. inProcess selects RunGroup (the whole invocation is this group) over spawning a child process.
// BeforeSpawn hooks (parent only), BeforeEach and AfterEach hooks run per member.
func runGroup(ctx context.Context, members []*ExtensionTestSpec, inProcess bool, afterRun func(spec *ExtensionTestSpec, res *ExtensionTestResult)) []*ExtensionTestResult {
	names := make([]string, len(members))
	for i, m := range members {
		names[i] = m.Name
	}

	var raw []*ExtensionTestResult
	start := time.Now().UTC()
	first := members[0]
	switch {
	case inProcess && first.RunGroup != nil:
		prepareGroupMembers(members)
		raw = first.RunGroup(ctx, names)
	case !inProcess && first.RunGroupParallel != nil:
		env, timeout := runBeforeSpawnForGroup(members)
		prepareGroupMembers(members)
		raw = first.RunGroupParallel(ctx, names, env, timeout)
	default:
		// No group-aware runner: run members one after another, as ordinary specs. In a spawned child we
		// must run in-process to avoid recursion.
		prepareGroupMembers(members)
		results := make([]*ExtensionTestResult, 0, len(members))
		for _, m := range members {
			res := runSpec(ctx, m, inProcess)
			res.Name = m.Name // runners may not know the name
			results = append(results, res)
		}
		raw = results
	}
	end := time.Now().UTC()

	byName := make(map[string]*ExtensionTestResult, len(raw))
	for _, r := range raw {
		if r != nil {
			byName[r.Name] = r
		}
	}

	results := make([]*ExtensionTestResult, 0, len(members))
	for _, m := range members {
		res, ok := byName[m.Name]
		if !ok {
			res = &ExtensionTestResult{
				Name:   m.Name,
				Result: ResultFailed,
				Error:  fmt.Sprintf("ordered group %q produced no result for test %q", m.OrderedGroup.Name, m.Name),
			}
		}
		finalizeResult(res, m, start, end)
		afterRun(m, res)
		results = append(results, res)
	}
	return results
}

// runBeforeSpawnForGroup runs members' BeforeSpawn hooks (skipped in spawned children) and merges the
// resulting options: environments are merged in member order, timeouts are summed.
func runBeforeSpawnForGroup(members []*ExtensionTestSpec) (map[string]string, time.Duration) {
	merged := map[string]string{}
	var total time.Duration
	runHooks := os.Getenv(SpawnedChildEnv) != "1"
	for _, m := range members {
		options := &SpawnOptions{Env: maps.Clone(m.Env), Timeout: m.Timeout}
		if runHooks {
			for _, task := range m.beforeSpawn {
				task.Run(m.Name, options)
			}
			m.Env = maps.Clone(options.Env)
			m.Timeout = options.Timeout
		}
		maps.Copy(merged, options.Env)
		if options.Timeout > 0 {
			total += options.Timeout
		} else {
			total += defaultGroupMemberTimeout
		}
	}
	return merged, total
}

// prepareGroupMembers runs every member's BeforeEach hooks, in member order, before the group starts.
func prepareGroupMembers(members []*ExtensionTestSpec) {
	for _, m := range members {
		for _, task := range m.beforeEach {
			snapshot := *m
			snapshot.Env = maps.Clone(m.Env)
			task.Run(snapshot)
		}
	}
}
