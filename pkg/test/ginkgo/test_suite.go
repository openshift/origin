package ginkgo

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2/types"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	
	"github.com/openshift/origin/pkg/test/extensions"
)

var re = regexp.MustCompile(`.*\[Timeout:(.[^\]]*)\]`)

func extensionTestSpecsToOriginTestCases(specs extensions.ExtensionTestSpecs) ([]*testCase, error) {
	var tests []*testCase
	for _, spec := range specs {
		tc := &testCase{
			name:    spec.Name,
			rawName: spec.Name,
			binary:  spec.Binary,
			spec:    spec,
		}

		// Override timeout from suite with `[Timeout:X]` duration
		if match := re.FindStringSubmatch(tc.name); match != nil {
			testTimeOut, err := time.ParseDuration(match[1])
			if err != nil {
				return nil, errors.WithMessage(err, "failed to parse test timeout")
			}
			logrus.WithField("test", tc.name).Debugf("Overriding test timeout to %s", testTimeOut)
			tc.testTimeout = testTimeOut
		}

		tests = append(tests, tc)
	}

	return tests, nil
}

type testCase struct {
	// name is the fully labeled test name as reported by openshift-tests
	// this is being used for placing tests in buckets, as well as filtering
	// them out based suite being currently executed
	name string
	// rawName is the name as reported by external binary
	rawName string

	// binaryName is the name of the binary to execute for internal tests
	binaryName string
	// binary is the reference when using an external binary
	binary *extensions.TestBinary

	// spec contains the extension test spec with all test metadata
	spec      *extensions.ExtensionTestSpec
	locations []types.CodeLocation

	// identifies which tests can be run in parallel (ginkgo runs suites linearly)
	testExclusion string
	// specific timeout for the current test. When set, it overrides the current
	// suite timeout
	testTimeout time.Duration

	start           time.Time
	end             time.Time
	duration        time.Duration
	testOutputBytes []byte

	flake               bool
	failed              bool
	skipped             bool
	success             bool
	timedOut            bool
	extensionTestResult *extensions.ExtensionTestResult

	previous *testCase

	// members is set for an ordered group unit: a synthetic test that stands for all
	// specs of a Ginkgo OrderedGroup container, which must run in a single process.
	// The members carry the per-test results.
	members []*testCase
	// inOrderedGroupUnit is set by newOrderedGroupUnit on every test it puts into a group unit,
	// meaning the test ran in one process together with the other members of its OrderedGroup
	// container, and may depend on the state they set up (BeforeAll, earlier specs).
	//
	// Units are expanded back into their members before results are processed, so this flag is
	// how later stages, performRetries in particular, still know that. Retrying such a test on its
	// own would run it without that state, so it is not retried (group retries are not supported
	// yet).
	//
	// The spec's OrderedGroup is not enough for this: it only says the test belongs to an
	// OrderedGroup container. Members of groups that collapseOrderedGroups leaves alone (groups
	// with NodeResource tests, a group filtered down to a single test) have it set too, but are
	// not put into a unit, so their flag stays false: they run in their own process like any other
	// test and can be retried.
	inOrderedGroupUnit bool
}

func (t *testCase) Retry() *testCase {
	copied := &testCase{
		name:          t.name,
		spec:          t.spec,
		binary:        t.binary,
		rawName:       t.rawName,
		binaryName:    t.binaryName,
		locations:     t.locations,
		testExclusion: t.testExclusion,
		testTimeout:   t.testTimeout,

		previous: t,
	}
	return copied
}

// isOrderedGroup returns true for a group unit created by collapseOrderedGroups.
func (t *testCase) isOrderedGroup() bool {
	return len(t.members) > 0
}

// tests returns the tests that run in the process of t: the members of a group unit,
// or t itself.
func (t *testCase) tests() []*testCase {
	if t.isOrderedGroup() {
		return t.members
	}
	return []*testCase{t}
}

// orderedGroupKeyOf returns the key of the Ginkgo OrderedGroup container t belongs to, and false
// when it doesn't belong to one.
func orderedGroupKeyOf(t *testCase) (orderedGroupKey, bool) {
	if t.spec == nil || t.spec.ExtensionTestSpec == nil || t.spec.OrderedGroup == nil {
		return orderedGroupKey{}, false
	}
	return orderedGroupKey{binary: t.binary, id: t.spec.OrderedGroup.ID}, true
}

type orderedGroupKey struct {
	binary *extensions.TestBinary
	id     string
}

// countOrderedGroupMembers returns the number of members of each group in specs.
func countOrderedGroupMembers(specs extensions.ExtensionTestSpecs) map[orderedGroupKey]int {
	totals := map[orderedGroupKey]int{}
	for _, s := range specs {
		if s.ExtensionTestSpec != nil && s.OrderedGroup != nil {
			totals[orderedGroupKey{binary: s.Binary, id: s.OrderedGroup.ID}]++
		}
	}
	return totals
}

// schedulingTags decide where a test runs. When members of one group disagree on them, the unit
// goes wherever the first matching check puts it (see anyTestName).
var schedulingTags = []string{"[Serial]", "[Early]", "[Late]", "[Disruptive]"}

// collapseOrderedGroups replaces all members of each OrderedGroup container with a single group
// unit, so that they get scheduled, sharded and executed together. The unit takes the place of
// its first member. Containers with NodeResource tests are left alone, and so is a group with a
// single remaining member, which runs correctly on its own.
//
// totals holds the number of members each group has before any filtering, and is used to warn
// about partial groups. It may be nil.
func collapseOrderedGroups(tests []*testCase, totals map[orderedGroupKey]int) []*testCase {
	groups := map[orderedGroupKey][]*testCase{}
	for _, t := range tests {
		if key, ok := orderedGroupKeyOf(t); ok {
			groups[key] = append(groups[key], t)
		}
	}

	units := map[orderedGroupKey]*testCase{}
	for key, members := range groups {
		if slices.ContainsFunc(members, isNodeResourceTest) {
			logrus.Warningf("Ordered group %q contains NodeResource tests, its tests will not run as one unit",
				members[0].spec.OrderedGroup.Name)
			continue
		}
		if total, ok := totals[key]; ok && total > len(members) {
			logrus.Warningf("Ordered group %q was filtered down to %d of %d tests, the remaining tests will run without the steps of the missing ones",
				members[0].spec.OrderedGroup.Name, len(members), total)
		}
		if len(members) == 1 {
			continue
		}
		units[key] = newOrderedGroupUnit(members)
	}

	result := make([]*testCase, 0, len(tests))
	for _, t := range tests {
		// unit stays nil for tests outside of any group and for groups that were not collapsed.
		var unit *testCase
		if key, inGroup := orderedGroupKeyOf(t); inGroup {
			unit = units[key]
		}

		switch {
		case unit == nil:
			result = append(result, t)
		case t == unit.members[0]:
			// The unit takes the place of its first member.
			result = append(result, unit)
		default:
			// Any other member is represented by the unit.
		}
	}
	return result
}

func newOrderedGroupUnit(members []*testCase) *testCase {
	first := members[0]

	// Bucketing and Serial detection look at the member names (see anyTestName), so the unit name
	// is only used for display and sharding.
	name := first.spec.OrderedGroup.Name
	warnOnConflictingSchedulingTags(name, members)

	for _, m := range members {
		m.inOrderedGroupUnit = true
	}

	specCopy := *first.spec.ExtensionTestSpec
	specCopy.Name = name
	// The unit is not itself a member of the group.
	specCopy.OrderedGroup = nil
	// Conflicts and taints are united. Tolerations are intersected: the unit may only run under
	// a taint that every member tolerates.
	var isolation extensiontests.Isolation
	for i, m := range members {
		iso := m.spec.Resources.Isolation
		isolation.Conflict = appendUnique(isolation.Conflict, iso.Conflict...)
		isolation.Taint = appendUnique(isolation.Taint, iso.Taint...)
		if i == 0 {
			isolation.Toleration = appendUnique(nil, iso.Toleration...)
		} else {
			isolation.Toleration = slices.DeleteFunc(isolation.Toleration, func(t string) bool {
				return !slices.Contains(iso.Toleration, t)
			})
		}
	}
	specCopy.Resources.Isolation = isolation

	return &testCase{
		name:    name,
		rawName: name,
		binary:  first.binary,
		spec:    &extensions.ExtensionTestSpec{ExtensionTestSpec: &specCopy, Binary: first.binary},
		members: members,
	}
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
			logrus.Warningf("Ordered group %q: %d of %d tests have %s, put scheduling tags on the group container",
				group, with, len(members), tag)
		}
	}
}

func appendUnique(dst []string, values ...string) []string {
	for _, v := range values {
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

// anyTestName returns true when match returns true for the name of a test or of any member of a
// group unit. Scheduling decisions use it, so a unit goes to the first bucket that any of its
// members matches, and runs serially when any member is serial.
func anyTestName(t *testCase, match func(name string) bool) bool {
	return slices.ContainsFunc(t.tests(), func(tc *testCase) bool { return match(tc.name) })
}

// anyTestNameContains is anyTestName for a substring match.
func anyTestNameContains(t *testCase, substr string) bool {
	return anyTestName(t, func(name string) bool { return strings.Contains(name, substr) })
}

// expandOrderedGroups replaces each group unit with its members.
func expandOrderedGroups(tests []*testCase) []*testCase {
	result := make([]*testCase, 0, len(tests))
	for _, t := range tests {
		result = append(result, t.tests()...)
	}
	return result
}

// countTests returns the number of tests, counting the members of group units.
func countTests(tests []*testCase) int {
	n := 0
	for _, t := range tests {
		n += len(t.tests())
	}
	return n
}

type ClusterStabilityDuringTest string

var (
	// Stable means that at no point during testing do we expect a component to take downtime and upgrades are not happening.
	Stable ClusterStabilityDuringTest = "Stable"
	// TODO only bring this back if we have some reason to collect Upgrade specific information.  I can't think of reason.
	// TODO please contact @deads2k for vetting if you think you found something
	// Upgrade    ClusterStabilityDuringTest = "Upgrade"
	// Disruptive means that the suite is expected to induce outages to the cluster.
	// Some of the more sensitive monitor tests have their junit results converted to flakes
	// so that failures caused by intentional disruption are visible but cannot cause job failures.
	// Not all monitor tests are flaked — critical invariants still produce
	// hard failures.
	Disruptive ClusterStabilityDuringTest = "Disruptive"
	// SpotCheck means the job is a minimal, less-sensitive spot-check run. A subset of monitor
	// tests run, and some of the more sensitive ones have their junit results converted to flakes
	// so failures are visible but cannot cause job failures. Critical invariants still produce
	// hard failures.
	SpotCheck ClusterStabilityDuringTest = "SpotCheck"
)

type Kind int

const (
	KindInternal Kind = iota
	KindExternal
)

type TestSuite struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Kind        Kind   `json:"kind"`

	SuiteMatcher TestMatchFunc `json:"-"`

	// The number of times to execute each test in this suite.
	Count int `json:"count,omitempty"`
	// The maximum parallelism of this suite based on a minimum of 3 workers.
	// Otherwise, parallelism is automatically scaled down using 1/3 the parallelism value x the number of workers.
	// Jobs can explicitly set the parallelism value via max-parallel-tests
	Parallelism int `json:"parallelism,omitempty"`
	// The number of flakes that may occur before this test is marked as a failure.
	MaximumAllowedFlakes int `json:"maximumAllowedFlakes,omitempty"`

	ClusterStabilityDuringTest ClusterStabilityDuringTest `json:"clusterStabilityDuringTest,omitempty"`
	// DisableMonitorTests removes monitor tests that are not meaningful for this suite from the set
	// selected by ClusterStabilityDuringTest. Combined with any passed via --disable-monitor.
	DisableMonitorTests []string `json:"disableMonitorTests,omitempty"`

	TestTimeout time.Duration `json:"testTimeout,omitempty"`

	// OTE
	Parents    []string              `json:"parents,omitempty"`
	Qualifiers []string              `json:"qualifiers,omitempty"`
	Extension  *extensions.Extension `json:"-"`
}

type TestMatchFunc func(name string) bool

func (s *TestSuite) Filter(tests []*testCase) []*testCase {
	if s.SuiteMatcher == nil {
		return tests
	}

	matches := make([]*testCase, 0, len(tests))
	for _, test := range tests {
		if !s.SuiteMatcher(test.name) {
			continue
		}
		matches = append(matches, test)
	}
	return matches
}

func (s *TestSuite) AddRequiredMatchFunc(matchFn TestMatchFunc) {
	if matchFn == nil {
		return
	}
	if s.SuiteMatcher == nil {
		s.SuiteMatcher = matchFn
		return
	}

	originalMatchFn := s.SuiteMatcher
	s.SuiteMatcher = func(name string) bool {
		return originalMatchFn(name) && matchFn(name)
	}
}

func testNames(tests []*testCase) []string {
	var names []string
	for _, t := range tests {
		names = append(names, t.name)
	}
	return names
}
