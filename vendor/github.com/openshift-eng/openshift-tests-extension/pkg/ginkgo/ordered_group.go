package ginkgo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"

	"github.com/openshift-eng/openshift-tests-extension/pkg/dbtime"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"

	ext "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

// orderedGroups collects the members of the ordered groups (containers decorated with g.OrderedGroup())
// while the suite is walked, and records the errors found on the way.
type orderedGroups struct {
	runner *ginkgoRunner
	byID   map[uint]*orderedGroup
	errs   []error
}

func newOrderedGroups(runner *ginkgoRunner) *orderedGroups {
	return &orderedGroups{runner: runner, byID: map[uint]*orderedGroup{}}
}

// add registers testCase, which runs spec, with the ordered group of spec, if any, and sets
// testCase.Group. It must be called in definition order.
func (g *orderedGroups) add(testCase *ext.ExtensionTestSpec, spec types.TestSpec) {
	if err := validateOrderedGroupPlacement(spec); err != nil {
		g.errs = append(g.errs, err)
		return
	}
	container, ok := spec.OrderedContainer()
	if !ok || !container.MarkedOrderedGroup {
		return
	}

	group, ok := g.byID[container.ID]
	if !ok {
		group = newOrderedGroup(g.runner, strconv.FormatUint(uint64(container.ID), 10), container.Text)
		g.byID[container.ID] = group
	}
	if err := group.add(testCase, spec); err != nil {
		g.errs = append(g.errs, err)
	}
}

// err returns the errors found while adding specs.
func (g *orderedGroups) err() error {
	return errors.Join(g.errs...)
}

// orderedGroupKind is the Group.Kind of a Ginkgo ordered container.
const orderedGroupKind = "ordered"

// orderedGroup is one ordered group: the extension view of it, shared by all its members, and the Ginkgo
// specs behind the members.
type orderedGroup struct {
	info    *ext.Group
	members []groupMember // in definition order
	names   sets.Set[string]
	runner  *ginkgoRunner
}

// groupMember pairs a member of an ordered group with the Ginkgo spec it runs.
type groupMember struct {
	test         *ext.ExtensionTestSpec
	spec         types.TestSpec
	leafLocation string // code location of the It, used to match the spec report
}

func newOrderedGroup(runner *ginkgoRunner, id, name string) *orderedGroup {
	group := &orderedGroup{
		names:  sets.New[string](),
		runner: runner,
	}
	group.info = ext.NewGroup(id, name, orderedGroupKind, group.run)
	return group
}

func (g *orderedGroup) add(testCase *ext.ExtensionTestSpec, spec types.TestSpec) error {
	testCase.Group = g.info
	if g.names.Has(testCase.Name) {
		return fmt.Errorf("%q: ordered group %q has more than one test with this name; names must be unique within a group",
			testCase.Name, g.info.Name)
	}
	g.names.Insert(testCase.Name)

	g.members = append(g.members, groupMember{
		test:         testCase,
		spec:         spec,
		leafLocation: spec.LeafNodeLocation().String(),
	})
	return nil
}

// run runs the given members in a single Ginkgo run, in definition order, so BeforeAll/AfterAll run once
// and specs after a failure are skipped. It implements ext.GroupRunner: results are index-aligned
// with tests, and a test that isn't a member of the group or got no report gets nil.
func (g *orderedGroup) run(ctx context.Context, tests ext.ExtensionTestSpecs) []*ext.ExtensionTestResult {
	positions := make(map[*ext.ExtensionTestSpec]int, len(tests))
	for i, test := range tests {
		positions[test] = i
	}

	// Walking g.members keeps definition order, whatever the order of tests.
	var members []groupMember
	var ginkgoSpecs []types.TestSpec
	for _, m := range g.members {
		if _, requested := positions[m.test]; requested {
			members = append(members, m)
			ginkgoSpecs = append(ginkgoSpecs, m.spec)
		}
	}

	suite, err := g.runner.runSpecGroup(ctx, ginkgoSpecs)
	pool := newReportPool(suite.SpecReports)
	suiteFailure := strings.Join(suite.SpecialSuiteFailureReasons, "; ")
	hasFailure := false

	results := make([]*ext.ExtensionTestResult, len(tests))
	var failed *ext.ExtensionTestSpec
	for _, m := range members {
		var result *ext.ExtensionTestResult
		if err != nil {
			result = &ext.ExtensionTestResult{Result: ext.ResultFailed, Error: fmt.Sprintf("couldn't run ginkgo group: %v", err)}
		} else if report := pool.take(m); report != nil {
			result = groupReportToResult(m.test.Name, report)
			if !suite.SuiteSucceeded && suiteFailure != "" && report.State == types.SpecStateSkipped && report.NumAttempts == 0 && report.Failure.Message == "" {
				result.Result = ext.ResultFailed
				result.Error = suiteFailure
			}
			if result.Result == ext.ResultFailed {
				failed = m.test
			} else if failed != nil && !failed.Lifecycle.IsTerminal() && m.test.Lifecycle.IsTerminal() && skippedAfterOrderedFailure(report) {
				result.Result = ext.ResultFailed
				result.Error = fmt.Sprintf("blocking test could not run because informing member %q failed: %s", failed.Name, report.Failure.Message)
			}
		}
		results[positions[m.test]] = result
		hasFailure = hasFailure || result == nil || result.Result == ext.ResultFailed
	}
	// A suite failure outside any member still has to reach the parent.
	if !suite.SuiteSucceeded && suiteFailure != "" && !hasFailure {
		for _, result := range results {
			if result != nil {
				result.Result, result.Error = ext.ResultFailed, suiteFailure
			}
		}
	}
	return results
}

// Ginkgo emits these synthetic skips before attempting the next It. An explicit
// Skip in a running member has an attempt, even if it uses the same message.
func skippedAfterOrderedFailure(report *types.SpecReport) bool {
	return report.State == types.SpecStateSkipped && report.NumAttempts == 0 &&
		(report.Failure.Message == "Spec skipped because an earlier spec in an ordered container failed" ||
			report.Failure.Message == "Spec skipped because a BeforeAll node failed")
}

// groupReportToResult converts the report of a group member, keeping the report's own start and end time.
func groupReportToResult(name string, report *types.SpecReport) *ext.ExtensionTestResult {
	result := &ext.ExtensionTestResult{Name: name}
	specReportToResult(result, *report)
	if !report.StartTime.IsZero() {
		result.StartTime = dbtime.Ptr(report.StartTime.UTC())
	}
	if !report.EndTime.IsZero() {
		result.EndTime = dbtime.Ptr(report.EndTime.UTC())
	}
	return result
}

// reportPool hands out the spec reports of a group run to the members, each report at most once.
type reportPool struct {
	reports types.SpecReports
	used    []bool
}

func newReportPool(reports types.SpecReports) *reportPool {
	return &reportPool{reports: reports, used: make([]bool, len(reports))}
}

// take returns the first unused report of the member, or nil if there is none. It matches on the leaf
// location and the full text: text alone is ambiguous for members with the same text, e.g. table entries.
func (p *reportPool) take(m groupMember) *types.SpecReport {
	for i := range p.reports {
		report := &p.reports[i]
		if !p.used[i] && report.LeafNodeLocation.String() == m.leafLocation && report.FullText() == m.spec.Text() {
			p.used[i] = true
			return report
		}
	}
	return nil
}

// validateOrderedGroupPlacement fails when the spec carries the OrderedGroup label but its outermost Ordered
// container is not the one decorated with it. The label is inherited by nested specs, so this means it sits on a
// nested Ordered container or on a node that is not Ordered; either way it would silently not group.
func validateOrderedGroupPlacement(spec types.TestSpec) error {
	if container, ok := spec.OrderedContainer(); ok && container.MarkedOrderedGroup {
		return nil
	}
	if slices.Contains(spec.Labels(), ginkgo.OrderedGroupLabel) {
		return fmt.Errorf("%q: g.OrderedGroup() must decorate the outermost Ordered container", spec.Text())
	}
	return nil
}
