package ginkgo

import (
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/openshift-tests-extension/pkg/execution"
	"github.com/sirupsen/logrus"

	"github.com/openshift/origin/pkg/test/extensions"
)

// testUnit is what origin schedules, shards, buckets and dispatches: one test, or the selected members of a
// group that must run together in one child process. Its members are the same *testCase values as in the
// flat per-test view, so results are recorded on the tests directly.
type testUnit = execution.Unit[*testCase]

// groupKey identifies a group. The ID is only unique within one listing of one binary.
type groupKey struct {
	binary *extensions.TestBinary
	id     string
}

func groupKeyOf(t *testCase) (groupKey, bool) {
	if t.spec == nil || t.spec.ExtensionTestSpec == nil || t.spec.Group == nil {
		return groupKey{}, false
	}
	return groupKey{binary: t.binary, id: t.spec.Group.ID}, true
}

// countGroupMembers returns the number of members of each group in specs, as listed by the binaries.
func countGroupMembers(specs extensions.ExtensionTestSpecs) map[groupKey]int {
	totals := map[groupKey]int{}
	for _, s := range specs {
		if s.ExtensionTestSpec != nil && s.Group != nil {
			totals[groupKey{binary: s.Binary, id: s.Group.ID}]++
		}
	}
	return totals
}

// schedulingTags decide where a test runs. When members of one group disagree on them, the unit goes
// wherever the first matching check puts it (see unitAnyName).
var schedulingTags = []string{"[Serial]", "[Early]", "[Late]", "[Disruptive]"}

// planUnits partitions the selected tests into units, keeping the position of each group's first member.
// totals holds the group sizes before filtering, used to warn about partial groups; it may be nil.
// In the nodes/isolated suite a multi-member unit with a NodeResource member is rejected, because those
// tests run on the dedicated pool runner as singletons.
func planUnits(tests []*testCase, totals map[groupKey]int, suiteName string) ([]*testUnit, error) {
	partitions := execution.GroupBy(tests, groupKeyOf)

	units := make([]*testUnit, 0, len(partitions))
	for _, members := range partitions {
		first := members[0]
		if key, grouped := groupKeyOf(first); grouped && totals[key] > len(members) {
			logrus.Warningf("Group %q was filtered down to %d of %d tests, the remaining tests will run without the steps of the missing ones", first.spec.Group.Name, len(members), totals[key])
		}
		if len(members) == 1 {
			units = append(units, newUnit(members[0].name, members))
			continue
		}

		name := members[0].spec.Group.Name
		if suiteName == nodeResourceSuiteName {
			var offending []string
			for _, m := range members {
				if needsDedicatedPool(m) {
					offending = append(offending, m.name)
				}
			}
			if len(offending) > 0 {
				return nil, fmt.Errorf("suite %q: group %q cannot run as one unit because these members need the dedicated NodeResource pool: %s (members: %s)",
					suiteName, name, strings.Join(offending, ", "), joinNames(members))
			}
		}
		warnOnConflictingSchedulingTags(name, members)
		units = append(units, newUnit(name, members))
	}
	return units, nil
}

func joinNames(tests []*testCase) string {
	names := make([]string, len(tests))
	for i, t := range tests {
		names[i] = t.name
	}
	return strings.Join(names, ", ")
}

func newUnit(name string, members []*testCase) *testUnit {
	reqs := make([]execution.Requirements, len(members))
	for i, m := range members {
		if m.spec != nil && m.spec.ExtensionTestSpec != nil {
			iso := m.spec.Resources.Isolation
			reqs[i] = execution.Requirements{Conflicts: iso.Conflict, Taints: iso.Taint, Tolerations: iso.Toleration}
		}
	}
	return &testUnit{Name: name, Members: members, Requirements: execution.MergeRequirements(reqs)}
}

// singletonUnit wraps one test in a unit of its own.
func singletonUnit(t *testCase) *testUnit { return newUnit(t.name, []*testCase{t}) }

func singletonUnits(tests []*testCase) []*testUnit {
	units := make([]*testUnit, len(tests))
	for i, t := range tests {
		units[i] = singletonUnit(t)
	}
	return units
}

func warnOnConflictingSchedulingTags(group string, members []*testCase) {
	for _, tag := range schedulingTags {
		with := 0
		for _, m := range members {
			if strings.Contains(m.name, tag) {
				with++
			}
		}
		if with > 0 && with < len(members) {
			logrus.Warningf("Group %q: %d of %d tests have %s, put scheduling tags on the group container",
				group, with, len(members), tag)
		}
	}
}

// unitAnyName returns true when match returns true for the name of any member. Scheduling decisions use it,
// so a unit goes to the first bucket that any of its members matches, and runs serially when any member is
// serial. For a singleton it is the same check as on the test itself.
func unitAnyName(u *testUnit, match func(name string) bool) bool {
	return slices.ContainsFunc(u.Members, func(tc *testCase) bool { return match(tc.name) })
}

func unitAnyNameContains(u *testUnit, substr string) bool {
	return unitAnyName(u, func(name string) bool { return strings.Contains(name, substr) })
}

func isSerialUnit(u *testUnit) bool { return unitAnyNameContains(u, "[Serial]") }

// unitTests returns the tests of the units, in unit order.
func unitTests(units []*testUnit) []*testCase {
	var tests []*testCase
	for _, u := range units {
		tests = append(tests, u.Members...)
	}
	return tests
}

// countTests returns the number of tests in the units.
func countTests(units []*testUnit) int {
	n := 0
	for _, u := range units {
		n += len(u.Members)
	}
	return n
}

// copyUnits deep-copies the units: every test is copied and each unit is rebuilt over the copies, so every
// planned occurrence (bucket pass, --count repetition) has its own unit identity and member state.
func copyUnits(units []*testUnit) []*testUnit {
	copied := make([]*testUnit, 0, len(units))
	for _, u := range units {
		members := copyTests(u.Members)
		c := *u
		c.Members = members
		copied = append(copied, &c)
	}
	return copied
}

// multiMemberTests returns the tests that are in a unit with other tests. They ran in one process with
// their group and can't be retried on their own.
func multiMemberTests(units []*testUnit) map[*testCase]struct{} {
	set := map[*testCase]struct{}{}
	for _, u := range units {
		if len(u.Members) > 1 {
			for _, m := range u.Members {
				set[m] = struct{}{}
			}
		}
	}
	return set
}

// Early and Late are placed before the dedicated bucket, including for singletons.
func needsDedicatedPool(t *testCase) bool {
	return isNodeResourceTest(t) && !strings.Contains(t.name, "[Early]") && !strings.Contains(t.name, "[Late]")
}
