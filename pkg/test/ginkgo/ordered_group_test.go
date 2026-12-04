package ginkgo

import (
	"bytes"
	"context"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"

	"github.com/openshift/origin/pkg/monitor"
	"github.com/openshift/origin/pkg/test/extensions"
)

func groupMember(binary *extensions.TestBinary, name, groupID string, iso extensiontests.Isolation) *testCase {
	spec := &extensiontests.ExtensionTestSpec{Name: name, Labels: sets.New[string]()}
	spec.Resources.Isolation = iso
	if groupID != "" {
		spec.OrderedGroup = &extensiontests.OrderedGroup{ID: groupID, Name: "[sig-a] Group"}
	}
	return &testCase{
		name:    name,
		rawName: name,
		binary:  binary,
		spec:    &extensions.ExtensionTestSpec{ExtensionTestSpec: spec, Binary: binary},
	}
}

func names(tests []*testCase) []string {
	var out []string
	for _, t := range tests {
		out = append(out, t.name)
	}
	return out
}

func TestCollapseAndExpandOrderedGroups(t *testing.T) {
	binA, binB := &extensions.TestBinary{}, &extensions.TestBinary{}
	none := extensiontests.Isolation{}

	tests := []struct {
		name      string
		input     func() []*testCase
		collapsed []string
		members   map[string][]string
	}{
		{
			name: "ungrouped tests are untouched",
			input: func() []*testCase {
				return []*testCase{groupMember(binA, "a", "", none), groupMember(binA, "b", "", none)}
			},
			collapsed: []string{"a", "b"},
		},
		{
			name: "members collapse at the first member position under the group name",
			input: func() []*testCase {
				return []*testCase{
					groupMember(binA, "x", "", none),
					groupMember(binA, "[sig-a] Group step 1 [Serial]", "g1", none),
					groupMember(binA, "y", "", none),
					groupMember(binA, "[sig-a] Group step 2 [Disruptive][Serial]", "g1", none),
				}
			},
			collapsed: []string{"x", "[sig-a] Group", "y"},
			members: map[string][]string{
				"[sig-a] Group": {"[sig-a] Group step 1 [Serial]", "[sig-a] Group step 2 [Disruptive][Serial]"},
			},
		},
		{
			name: "partial groups only contain the remaining members",
			input: func() []*testCase {
				return []*testCase{groupMember(binA, "[sig-a] Group step 2", "g1", none), groupMember(binA, "[sig-a] Group step 3", "g1", none)}
			},
			collapsed: []string{"[sig-a] Group"},
			members:   map[string][]string{"[sig-a] Group": {"[sig-a] Group step 2", "[sig-a] Group step 3"}},
		},
		{
			name: "a single remaining member is not collapsed",
			input: func() []*testCase {
				return []*testCase{groupMember(binA, "[sig-a] Group step 2", "g1", none)}
			},
			collapsed: []string{"[sig-a] Group step 2"},
		},
		{
			name: "same id in different binaries stays separate",
			input: func() []*testCase {
				return []*testCase{
					groupMember(binA, "a1", "g1", none), groupMember(binB, "b1", "g1", none),
					groupMember(binA, "a2", "g1", none), groupMember(binB, "b2", "g1", none),
				}
			},
			collapsed: []string{"[sig-a] Group", "[sig-a] Group"},
		},
		{
			name: "NodeResource members are not collapsed",
			input: func() []*testCase {
				m := groupMember(binA, "n1", "g1", none)
				m.spec.Labels.Insert(NodeResourceLabel)
				return []*testCase{m, groupMember(binA, "n2", "g1", none)}
			},
			collapsed: []string{"n1", "n2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := tt.input()
			collapsed := collapseOrderedGroups(input, nil)
			if got := names(collapsed); !reflect.DeepEqual(got, tt.collapsed) {
				t.Fatalf("collapsed = %v, want %v", got, tt.collapsed)
			}
			for _, c := range collapsed {
				if want, ok := tt.members[c.name]; ok && c.isOrderedGroup() {
					got := names(c.members)
					if !reflect.DeepEqual(got, want) {
						t.Errorf("members of %q = %v, want %v", c.name, got, want)
					}
				}
				if _, ok := orderedGroupKeyOf(c); ok && c.isOrderedGroup() {
					t.Errorf("unit %q must not itself be a group member", c.name)
				}
				for _, m := range c.tests() {
					if m.inOrderedGroupUnit != c.isOrderedGroup() {
						t.Errorf("%q: inOrderedGroupUnit = %v, want %v", m.name, m.inOrderedGroupUnit, c.isOrderedGroup())
					}
				}
			}
			// expansion keeps members together, so only the set of tests is comparable
			got, want := names(expandOrderedGroups(collapsed)), names(input)
			slices.Sort(got)
			slices.Sort(want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("expanded = %v, want %v", got, want)
			}
		})
	}
}

func TestOrderedGroupUnitIsolationAndTimeout(t *testing.T) {
	bin := &extensions.TestBinary{}
	m1 := groupMember(bin, "m1 [Serial]", "g", extensiontests.Isolation{Conflict: []string{"a"}, Taint: []string{"t"}, Toleration: []string{"x", "y"}})
	m2 := groupMember(bin, "m2", "g", extensiontests.Isolation{Conflict: []string{"a", "b"}, Toleration: []string{"y", "z"}})
	m1.testTimeout = 5
	unit := collapseOrderedGroups([]*testCase{m1, m2}, nil)[0]

	iso := unit.spec.Resources.Isolation
	if !reflect.DeepEqual(iso.Conflict, []string{"a", "b"}) || !reflect.DeepEqual(iso.Taint, []string{"t"}) || !reflect.DeepEqual(iso.Toleration, []string{"y"}) {
		t.Errorf("unexpected merged isolation: %+v", iso)
	}
	if !isSerialTest(unit) {
		t.Errorf("group with a [Serial] member must be serial")
	}
	if got := newCommandContext(nil, 10).effectiveTimeout(unit); got != 15 {
		t.Errorf("effective timeout = %v, want 15", got)
	}
	// the original member specs must not be modified
	if len(m1.spec.Resources.Isolation.Conflict) != 1 {
		t.Errorf("member isolation was modified")
	}
}

func TestOrderedGroupSharding(t *testing.T) {
	bin := &extensions.TestBinary{}
	var tests []*testCase
	for _, n := range []string{"s1", "s2", "s3"} {
		tests = append(tests, groupMember(bin, n, "g", extensiontests.Isolation{}))
	}
	tests = collapseOrderedGroups(tests, nil)
	if len(tests) != 1 {
		t.Fatalf("expected one unit, got %d", len(tests))
	}
	const shards = 4
	total := 0
	for id := 1; id <= shards; id++ {
		selected, err := (&HashSharder{}).Shard(tests, shards, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range selected {
			total += len(s.members)
		}
	}
	if total != 3 {
		t.Errorf("members seen across shards = %d, want 3 (all in exactly one shard)", total)
	}
}

func TestCopyTestsDeepCopiesMembers(t *testing.T) {
	bin := &extensions.TestBinary{}
	unit := collapseOrderedGroups([]*testCase{
		groupMember(bin, "m1", "g", extensiontests.Isolation{}),
		groupMember(bin, "m2", "g", extensiontests.Isolation{}),
	}, nil)[0]

	c := copyTests([]*testCase{unit})[0]
	if len(c.members) != 2 || c.members[0] == unit.members[0] {
		t.Errorf("members must be deep copied")
	}
}

func TestOrderedGroupTests(t *testing.T) {
	bin := &extensions.TestBinary{}
	single := &testCase{name: "single"}
	if got := single.tests(); len(got) != 1 || got[0] != single {
		t.Errorf("tests of a single test = %v, want the test itself", got)
	}
	unit := collapseOrderedGroups([]*testCase{
		groupMember(bin, "m1", "g", extensiontests.Isolation{}),
		groupMember(bin, "m2", "g", extensiontests.Isolation{}),
	}, nil)[0]
	if got := unit.tests(); !reflect.DeepEqual(got, unit.members) {
		t.Errorf("tests of a group = %v, want its members", got)
	}
}

func TestApplyExtensionResult(t *testing.T) {
	tests := []struct {
		name   string
		result extensiontests.Result
		want   TestState
	}{
		{"passed", extensiontests.ResultPassed, TestSucceeded},
		{"failed", extensiontests.ResultFailed, TestFailed},
		{"skipped", extensiontests.ResultSkipped, TestSkipped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := &testRunResult{testState: TestUnknown}
			applyExtensionResult(ret, &extensions.ExtensionTestResult{ExtensionTestResult: &extensiontests.ExtensionTestResult{Result: tt.result}})
			if ret.testState != tt.want {
				t.Errorf("state = %v, want %v", ret.testState, tt.want)
			}
		})
	}
}

func TestCommandStringForGroup(t *testing.T) {
	bin := &extensions.TestBinary{}
	unit := collapseOrderedGroups([]*testCase{
		groupMember(bin, "m1", "g", extensiontests.Isolation{}),
		groupMember(bin, "m2", "g", extensiontests.Isolation{}),
	}, nil)[0]
	tests := []struct {
		name string
		test *testCase
		want string
	}{
		{name: "single test", test: &testCase{name: "single"}, want: ` run-test "single"`},
		{name: "group", test: unit, want: ` run-test -n "m1" -n "m2"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := newCommandContext(nil, 0).commandString(tt.test); !strings.HasSuffix(got, tt.want) {
				t.Errorf("commandString = %q, want suffix %q", got, tt.want)
			}
		})
	}
}

func TestRunTestInNewProcessWithoutRunning(t *testing.T) {
	bin := &extensions.TestBinary{}
	newUnit := func() *testCase {
		return collapseOrderedGroups([]*testCase{
			groupMember(bin, "m1", "g", extensiontests.Isolation{}),
			groupMember(bin, "m2", "g", extensiontests.Isolation{}),
		}, nil)[0]
	}
	noBinary := newUnit()
	noBinary.binary = nil
	skipped := newUnit()
	skipped.skipped = true

	tests := []struct {
		name  string
		test  *testCase
		names []string
		want  TestState
	}{
		{name: "skipped group skips every member", test: skipped, names: []string{"m1", "m2"}, want: TestSkipped},
		{name: "group without a binary fails every member", test: noBinary, names: []string{"m1", "m2"}, want: TestFailed},
		{name: "single test without a binary fails", test: &testCase{name: "single"}, names: []string{"single"}, want: TestFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results := newCommandContext(nil, 0).RunTestInNewProcess(context.Background(), tt.test)
			if len(results) != len(tt.names) {
				t.Fatalf("got %d results, want %d", len(results), len(tt.names))
			}
			for i, r := range results {
				if r.name != tt.names[i] || r.testState != tt.want {
					t.Errorf("result %d = %s/%v, want %s/%v", i, r.name, r.testState, tt.names[i], tt.want)
				}
			}
		})
	}
}

func TestCollapseWarnsOnPartialGroupAndConflictingTags(t *testing.T) {
	bin := &extensions.TestBinary{}
	var buf bytes.Buffer
	logrus.SetOutput(&buf)
	defer logrus.SetOutput(os.Stderr)

	m1 := groupMember(bin, "m1 [Serial]", "g", extensiontests.Isolation{})
	m2 := groupMember(bin, "m2", "g", extensiontests.Isolation{})
	collapseOrderedGroups([]*testCase{m1, m2}, map[orderedGroupKey]int{{binary: bin, id: "g"}: 3})

	partial := strings.Contains(buf.String(), "filtered down to 2 of 3")
	conflicting := strings.Contains(buf.String(), "have [Serial]")
	if !partial || !conflicting {
		t.Errorf("partial warning = %v, conflicting tag warning = %v, want both", partial, conflicting)
	}
}

func TestRunOneTestAbortsOnFailedMember(t *testing.T) {
	bin := &extensions.TestBinary{}
	newUnit := func() *testCase {
		return collapseOrderedGroups([]*testCase{
			groupMember(bin, "m1", "g", extensiontests.Isolation{}),
			groupMember(bin, "m2", "g", extensiontests.Isolation{}),
		}, nil)[0]
	}
	noBinary := newUnit()
	noBinary.binary = nil
	skipped := newUnit()
	skipped.skipped = true

	tests := []struct {
		name      string
		test      *testCase
		wantAbort bool
	}{
		{name: "failed members abort", test: noBinary, wantAbort: true},
		{name: "skipped members don't abort", test: skipped, wantAbort: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aborted := false
			r := &testSuiteRunnerImpl{
				commandContext:    newCommandContext(nil, 0),
				testOutput:        newTestOutputConfig(&sync.Mutex{}, io.Discard, monitor.NewRecorder(), false),
				testSuiteProgress: newTestSuiteProgress(2),
				maybeAbortOnFailureFn: func(h *testRunResultHandle) {
					aborted = aborted || isTestFailed(h.testState)
				},
			}
			r.RunOneTest(context.Background(), tt.test)
			if aborted != tt.wantAbort {
				t.Errorf("aborted = %v, want %v", aborted, tt.wantAbort)
			}
			for _, m := range tt.test.members {
				if m.failed != tt.wantAbort || m.skipped == tt.wantAbort {
					t.Errorf("member %q: failed = %v, skipped = %v", m.name, m.failed, m.skipped)
				}
			}
		})
	}
}

func TestOrderedGroupUnitBucketing(t *testing.T) {
	bin := &extensions.TestBinary{}
	unit := collapseOrderedGroups([]*testCase{
		groupMember(bin, "[sig-cli] Group step 1", "g", extensiontests.Isolation{}),
		groupMember(bin, "[sig-cli] Group oc adm must-gather step 2 [Late]", "g", extensiontests.Isolation{}),
	}, nil)[0]

	tests := []struct {
		substr string
		want   bool
	}{
		{substr: "[Late]", want: true},
		{substr: "[sig-cli] Group oc adm must-gather", want: true}, // text outside tags counts too
		{substr: "[Early]", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.substr, func(t *testing.T) {
			if got := anyTestNameContains(unit, tt.substr); got != tt.want {
				t.Errorf("anyTestNameContains(unit, %q) = %v, want %v", tt.substr, got, tt.want)
			}
		})
	}
	if isSerialTest(unit) {
		t.Errorf("unit without [Serial] members must not be serial")
	}
}
