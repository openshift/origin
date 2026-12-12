// Unit tests of ordered group planning and dispatch in origin: building units from listed tests, their
// placement (buckets, serial, shards, NodeResource), copies and retries, and running one unit. The
// end-to-end path with a real extension binary is in ordered_group_binary_test.go.
package ginkgo

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"

	"github.com/openshift/origin/pkg/monitor"
	"github.com/openshift/origin/pkg/test/extensions"
)

// newTC returns a test case listed by binary. Options put it in a group or give it isolation requirements.
func newTC(binary *extensions.TestBinary, name string, opts ...func(*extensiontests.ExtensionTestSpec)) *testCase {
	spec := &extensiontests.ExtensionTestSpec{Name: name, Labels: sets.New[string]()}
	for _, opt := range opts {
		opt(spec)
	}
	return &testCase{
		name:    name,
		rawName: name,
		binary:  binary,
		spec:    &extensions.ExtensionTestSpec{ExtensionTestSpec: spec, Binary: binary},
	}
}

// inGroup makes the test a member of the group with the given listing-local ID. Its display name is
// "[sig-a] Group <id>".
func inGroup(id string) func(*extensiontests.ExtensionTestSpec) {
	return func(spec *extensiontests.ExtensionTestSpec) {
		spec.Group = extensiontests.NewGroup(id, "[sig-a] Group "+id, "ordered", nil)
	}
}

func withIsolation(iso extensiontests.Isolation) func(*extensiontests.ExtensionTestSpec) {
	return func(spec *extensiontests.ExtensionTestSpec) { spec.Resources.Isolation = iso }
}

func unitNames(units []*testUnit) []string {
	var out []string
	for _, u := range units {
		out = append(out, u.Name)
	}
	return out
}

func memberNames(u *testUnit) []string {
	var out []string
	for _, m := range u.Members {
		out = append(out, m.name)
	}
	return out
}

func TestPlanUnits(t *testing.T) {
	binA, binB := &extensions.TestBinary{}, &extensions.TestBinary{}
	sameName := func(tc *testCase) *testCase { tc.spec.Group.Name = "same"; return tc }

	tests := []struct {
		name  string
		input []*testCase
		units []string   // unit names, in order
		want  [][]string // member names of each unit
	}{
		{
			name:  "ungrouped tests are one unit each",
			input: []*testCase{newTC(binA, "a"), newTC(binA, "b")},
			units: []string{"a", "b"},
			want:  [][]string{{"a"}, {"b"}},
		},
		{
			name: "members form one unit at the position of the first member, named after the group",
			input: []*testCase{
				newTC(binA, "x"),
				newTC(binA, "g1 step 2", inGroup("g1")),
				newTC(binA, "y"),
				newTC(binA, "g1 step 1", inGroup("g1")),
			},
			units: []string{"x", "[sig-a] Group g1", "y"},
			want:  [][]string{{"x"}, {"g1 step 2", "g1 step 1"}, {"y"}},
		},
		{
			name:  "the same group ID in different binaries is not one group",
			input: []*testCase{newTC(binA, "a1", inGroup("g")), newTC(binB, "b1", inGroup("g")), newTC(binA, "a2", inGroup("g"))},
			units: []string{"[sig-a] Group g", "b1"},
			want:  [][]string{{"a1", "a2"}, {"b1"}},
		},
		{
			name: "groups with the same display name but different IDs stay separate",
			input: []*testCase{
				sameName(newTC(binA, "a1", inGroup("g1"))), sameName(newTC(binA, "b1", inGroup("g2"))),
				sameName(newTC(binA, "a2", inGroup("g1"))), sameName(newTC(binA, "b2", inGroup("g2"))),
			},
			units: []string{"same", "same"},
			want:  [][]string{{"a1", "a2"}, {"b1", "b2"}},
		},
		{
			name:  "a group filtered down to one test is a singleton unit named after the test",
			input: []*testCase{newTC(binA, "g1 step 2", inGroup("g1"))},
			units: []string{"g1 step 2"},
			want:  [][]string{{"g1 step 2"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			units, err := planUnits(tt.input, nil, "openshift/conformance/parallel")
			if err != nil {
				t.Fatal(err)
			}
			if got := unitNames(units); !slices.Equal(got, tt.units) {
				t.Fatalf("units = %v, want %v", got, tt.units)
			}
			for i, u := range units {
				if !slices.Equal(memberNames(u), tt.want[i]) {
					t.Errorf("members of unit %d = %v, want %v", i, memberNames(u), tt.want[i])
				}
			}
		})
	}
}

func TestPlanUnitsMergesRequirements(t *testing.T) {
	bin := &extensions.TestBinary{}
	units, err := planUnits([]*testCase{
		newTC(bin, "m1", inGroup("g"), withIsolation(extensiontests.Isolation{Conflict: []string{"a", "b"}, Taint: []string{"t1"}, Toleration: []string{"x", "y"}})),
		newTC(bin, "m2", inGroup("g"), withIsolation(extensiontests.Isolation{Conflict: []string{"b", "c"}, Taint: []string{"t2"}, Toleration: []string{"y", "z"}})),
	}, nil, "s")
	if err != nil {
		t.Fatal(err)
	}
	req := units[0].Requirements
	if !slices.Equal(req.Conflicts, []string{"a", "b", "c"}) || !slices.Equal(req.Taints, []string{"t1", "t2"}) || !slices.Equal(req.Tolerations, []string{"y"}) {
		t.Errorf("requirements = %+v", req)
	}
	if req.Pools != nil {
		t.Errorf("origin has no pools, got %v", req.Pools)
	}
}

func TestPlanUnitsNodeResource(t *testing.T) {
	bin := &extensions.TestBinary{}
	build := func() []*testCase {
		m1 := newTC(bin, "m1", inGroup("g"))
		m2 := newTC(bin, "m2 [Serial]", inGroup("g"))
		m2.spec.Labels.Insert(NodeResourceLabel)
		return []*testCase{m1, m2}
	}

	t.Run("a multi-member unit with a NodeResource member is rejected in nodes/isolated", func(t *testing.T) {
		_, err := planUnits(build(), nil, nodeResourceSuiteName)
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, want := range []string{nodeResourceSuiteName, "[sig-a] Group g", "m2 [Serial]", "m1"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
	})

	for _, tag := range []string{"[Early]", "[Late]"} {
		t.Run(tag, func(t *testing.T) {
			tests := build()
			tests[0].name += " " + tag
			if _, err := planUnits(tests, nil, nodeResourceSuiteName); err == nil {
				t.Fatal("a peer's bucket tag masked a dedicated member")
			}
			tests[1].name += " " + tag
			if _, err := planUnits(tests, nil, nodeResourceSuiteName); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("the label alone permits grouped execution elsewhere", func(t *testing.T) {
		units, err := planUnits(build(), nil, "openshift/conformance/serial")
		if err != nil || len(units) != 1 || len(units[0].Members) != 2 {
			t.Fatalf("units = %v, err = %v", unitNames(units), err)
		}
	})

	t.Run("a singleton NodeResource test is fine in nodes/isolated", func(t *testing.T) {
		units, err := planUnits(build()[1:], nil, nodeResourceSuiteName)
		if err != nil || len(units) != 1 {
			t.Fatalf("units = %v, err = %v", unitNames(units), err)
		}
	})

	t.Run("each member is checked, whatever its tags say about buckets", func(t *testing.T) {
		tests := build()
		tests[0], tests[1] = tests[1], tests[0]
		if _, err := planUnits(tests, nil, nodeResourceSuiteName); err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestPlanUnitsWarnings(t *testing.T) {
	bin := &extensions.TestBinary{}
	var buf bytes.Buffer
	saved := logrus.StandardLogger().Out
	logrus.SetOutput(&buf)
	defer logrus.SetOutput(saved)

	m1 := newTC(bin, "m1 [Serial]", inGroup("g"))
	m2 := newTC(bin, "m2", inGroup("g"))
	if _, err := planUnits([]*testCase{m1, m2}, map[groupKey]int{{binary: bin, id: "g"}: 3}, "s"); err != nil {
		t.Fatal(err)
	}

	partial := strings.Contains(buf.String(), "filtered down to 2 of 3")
	conflicting := strings.Contains(buf.String(), "have [Serial]")
	buf.Reset()
	if _, err := planUnits([]*testCase{m1}, map[groupKey]int{{binary: bin, id: "g"}: 3}, "s"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "filtered down to 1 of 3") {
		t.Errorf("missing partial singleton warning: %s", &buf)
	}
	if !partial || !conflicting {
		t.Errorf("partial warning = %v, conflicting tag warning = %v, want both", partial, conflicting)
	}
}

func TestUnitPlacementUsesMemberNames(t *testing.T) {
	bin := &extensions.TestBinary{}
	units, _ := planUnits([]*testCase{
		newTC(bin, "[sig-cli] Group step 1", inGroup("g")),
		newTC(bin, "[sig-cli] Group oc adm must-gather step 2 [Late]", inGroup("g")),
	}, nil, "s")
	unit := units[0]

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
			if got := unitAnyNameContains(unit, tt.substr); got != tt.want {
				t.Errorf("unitAnyNameContains(unit, %q) = %v, want %v", tt.substr, got, tt.want)
			}
		})
	}
	if isSerialUnit(unit) {
		t.Errorf("unit without [Serial] members must not be serial")
	}

	serial, _ := planUnits([]*testCase{
		newTC(bin, "m1", inGroup("g")),
		newTC(bin, "m2 [Serial]", inGroup("g")),
	}, nil, "s")
	if !isSerialUnit(serial[0]) {
		t.Errorf("a unit with a [Serial] member must be serial")
	}
}

func TestShardingKeepsUnitsWhole(t *testing.T) {
	bin := &extensions.TestBinary{}
	var tests []*testCase
	for i := 0; i < 200; i++ {
		id := string(rune('A'+i%26)) + string(rune('a'+i/26))
		tests = append(tests,
			newTC(bin, "g"+id+" one", inGroup(id)),
			newTC(bin, "g"+id+" two", inGroup(id)))
	}
	units, err := planUnits(tests, nil, "s")
	if err != nil {
		t.Fatal(err)
	}

	const shards = 5
	seen := map[*testCase]int{}
	for id := 1; id <= shards; id++ {
		sharded, err := (&HashSharder{}).Shard(units, shards, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range sharded {
			if len(u.Members) != 2 {
				t.Fatalf("unit %q lost members: %v", u.Name, memberNames(u))
			}
			for _, m := range u.Members {
				seen[m]++
			}
		}
	}
	for _, m := range tests {
		if seen[m] != 1 {
			t.Errorf("test %q is in %d shards, want exactly 1", m.name, seen[m])
		}
	}
}

func TestCopyUnitsAreIndependent(t *testing.T) {
	bin := &extensions.TestBinary{}
	units, _ := planUnits([]*testCase{
		newTC(bin, "m1", inGroup("g"), withIsolation(extensiontests.Isolation{Conflict: []string{"c"}})),
		newTC(bin, "m2", inGroup("g")),
		newTC(bin, "solo"),
	}, nil, "s")

	copied := copyUnits(units)
	if copied[0] == units[0] || copied[1] == units[1] {
		t.Fatal("copies must have their own unit identity")
	}
	if copied[0].Name != units[0].Name || !slices.Equal(copied[0].Requirements.Conflicts, []string{"c"}) {
		t.Errorf("copy lost name or requirements: %+v", copied[0])
	}
	for i := range units[0].Members {
		if copied[0].Members[i] == units[0].Members[i] {
			t.Errorf("member %d is shared between the copy and the original", i)
		}
	}
	copied[0].Members[0].failed = true
	if units[0].Members[0].failed {
		t.Error("result of a copy leaked into the original")
	}
	if got := countTests(copied); got != 3 {
		t.Errorf("countTests = %d, want 3", got)
	}
}

func TestMultiMemberTests(t *testing.T) {
	bin := &extensions.TestBinary{}
	solo := newTC(bin, "solo")
	filtered := newTC(bin, "filtered", inGroup("h")) // the rest of its group was filtered out
	g1, g2 := newTC(bin, "g1", inGroup("g")), newTC(bin, "g2", inGroup("g"))
	units, _ := planUnits([]*testCase{solo, filtered, g1, g2}, nil, "s")

	set := multiMemberTests(units)
	if _, ok := set[g1]; !ok {
		t.Error("g1 ran with its group")
	}
	if _, ok := set[g2]; !ok {
		t.Error("g2 ran with its group")
	}
	if _, ok := set[solo]; ok {
		t.Error("a plain test is eligible for retries")
	}
	if _, ok := set[filtered]; ok {
		t.Error("a group member that ran alone is eligible for retries")
	}
}

type recordingStrategy struct {
	RetryOnceStrategy
	asked []string
}

func (s *recordingStrategy) GetMaxRetries(tc *testCase) int {
	s.asked = append(s.asked, tc.name)
	return 0
}

func TestPerformRetriesSkipsGroupedMembers(t *testing.T) {
	bin := &extensions.TestBinary{}
	solo := newTC(bin, "solo")
	g1 := newTC(bin, "g1", inGroup("g"))
	g2 := newTC(bin, "g2", inGroup("g"))
	for _, tc := range []*testCase{solo, g1, g2} {
		tc.failed = true
	}

	strategy := &recordingStrategy{}
	o := &GinkgoRunSuiteOptions{RetryStrategy: strategy, IOStreams: genericclioptions.IOStreams{Out: io.Discard}}
	failing := []*testCase{solo, g1, g2}
	grouped := map[*testCase]struct{}{g1: {}, g2: {}}
	o.performRetries(context.Background(), failing, failing, grouped, newCommandContext(nil, time.Minute), 1,
		newTestOutputConfig(&sync.Mutex{}, io.Discard, monitor.NewRecorder(), false), neverAbort)

	if !slices.Equal(strategy.asked, []string{"solo"}) {
		t.Errorf("strategy was asked about %v, want only the singleton", strategy.asked)
	}
}

func TestRunUnitAbortsOnFailedMember(t *testing.T) {
	bin := &extensions.TestBinary{}
	newGroupUnit := func() *testUnit {
		units, _ := planUnits([]*testCase{
			newTC(bin, "m1", inGroup("g")),
			newTC(bin, "m2", inGroup("g")),
		}, nil, "s")
		return units[0]
	}
	noBinary := newGroupUnit()
	for _, m := range noBinary.Members {
		m.binary = nil
	}
	skipped := newGroupUnit()
	for _, m := range skipped.Members {
		m.skipped = true
	}

	tests := []struct {
		name      string
		unit      *testUnit
		wantAbort bool
	}{
		// A unit without a binary is the simplest way to make every member fail without a child process.
		{name: "failed members abort", unit: noBinary, wantAbort: true},
		{name: "skipped members don't abort", unit: skipped, wantAbort: false},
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
			r.RunUnit(context.Background(), tt.unit)
			if aborted != tt.wantAbort {
				t.Errorf("aborted = %v, want %v", aborted, tt.wantAbort)
			}
			for _, m := range tt.unit.Members {
				if m.failed != tt.wantAbort || m.skipped == tt.wantAbort {
					t.Errorf("member %q: failed = %v, skipped = %v", m.name, m.failed, m.skipped)
				}
			}
		})
	}
}

// RunTestSpecs returns results in member order, so they are applied by position.
func TestApplyResults(t *testing.T) {
	rets := []*testRunResult{{name: "m1"}, {name: "m2"}, {name: "m3"}}
	result := func(r extensiontests.Result) *extensions.ExtensionTestResult {
		return &extensions.ExtensionTestResult{ExtensionTestResult: &extensiontests.ExtensionTestResult{Result: r}}
	}
	applyResults(rets, []*extensions.ExtensionTestResult{result(extensiontests.ResultPassed), result(extensiontests.ResultSkipped)})

	want := []TestState{TestSucceeded, TestSkipped, TestFailed}
	for i, ret := range rets {
		if ret.testState != want[i] {
			t.Errorf("%s: state = %s, want %s", ret.name, ret.testState, want[i])
		}
	}
	if !strings.Contains(string(rets[2].testOutputBytes), "no result") {
		t.Errorf("a test without a result must say so, got %q", rets[2].testOutputBytes)
	}
}

// Members run one after another in one child, so a unit's budget is the sum of its members' budgets.
func TestEffectiveTimeout(t *testing.T) {
	bin := &extensions.TestBinary{}
	withTimeout := func(tc *testCase, d time.Duration) *testCase { tc.testTimeout = d; return tc }
	c := newCommandContext(nil, 15*time.Minute)
	tests := []struct {
		name string
		unit *testUnit
		want time.Duration
	}{
		{name: "singleton with the suite default", unit: singletonUnit(newTC(bin, "a")), want: 15 * time.Minute},
		{name: "singleton with its own timeout", unit: singletonUnit(withTimeout(newTC(bin, "a"), time.Hour)), want: time.Hour},
		{
			name: "group mixing the suite default and an override",
			unit: newUnit("g", []*testCase{newTC(bin, "m1", inGroup("g")), withTimeout(newTC(bin, "m2", inGroup("g")), time.Hour)}),
			want: 75 * time.Minute,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := c.effectiveTimeout(tt.unit); got != tt.want {
				t.Errorf("effectiveTimeout = %v, want %v", got, tt.want)
			}
		})
	}
}

// --print-commands shows how each unit is dispatched.
func TestCommandString(t *testing.T) {
	bin := &extensions.TestBinary{}
	c := newCommandContext(nil, time.Minute)
	tests := []struct {
		name string
		unit *testUnit
		want string // suffix of the command
	}{
		{name: "singleton keeps the positional name", unit: singletonUnit(newTC(bin, "m1")), want: `run-test "m1"`},
		{
			name: "group requires the group and names every member",
			unit: newUnit("g", []*testCase{newTC(bin, "m1", inGroup("g")), newTC(bin, "m2", inGroup("g"))}),
			want: `run-test --require-group -n "m1" -n "m2"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := c.commandString(tt.unit); !strings.HasSuffix(got, tt.want) {
				t.Errorf("command = %q, want suffix %q", got, tt.want)
			}
		})
	}
}

type orderRecorder struct {
	mu    sync.Mutex
	units []string
}

func (r *orderRecorder) RunUnit(_ context.Context, u *testUnit) {
	time.Sleep(10 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.units = append(r.units, u.Name+"="+strings.Join(memberNames(u), "+"))
}

func TestExecuteRunsGroupUnitOnceWithSerialLast(t *testing.T) {
	bin := &extensions.TestBinary{}
	units, _ := planUnits([]*testCase{
		newTC(bin, "serial-first [Serial]"),
		newTC(bin, "g step 1", inGroup("g")),
		newTC(bin, "p1"),
		newTC(bin, "g step 2 [Serial]", inGroup("g")), // makes the whole group serial
		newTC(bin, "p2"),
	}, nil, "s")

	r := &orderRecorder{}
	execute(context.Background(), r, units, 4)

	if len(r.units) != 4 {
		t.Fatalf("ran %v, want 4 units", r.units)
	}
	parallel := r.units[:2]
	slices.Sort(parallel)
	if !slices.Equal(parallel, []string{"p1=p1", "p2=p2"}) {
		t.Errorf("parallel phase ran %v", parallel)
	}
	wantSerial := []string{"serial-first [Serial]=serial-first [Serial]", "[sig-a] Group g=g step 1+g step 2 [Serial]"}
	if !slices.Equal(r.units[2:], wantSerial) {
		t.Errorf("serial phase ran %v, want %v", r.units[2:], wantSerial)
	}
}

func TestExecuteReservesMergedConflictsOfAUnit(t *testing.T) {
	bin := &extensions.TestBinary{}
	units, _ := planUnits([]*testCase{
		newTC(bin, "m1", inGroup("g"), withIsolation(extensiontests.Isolation{Conflict: []string{"x"}})),
		newTC(bin, "m2", inGroup("g"), withIsolation(extensiontests.Isolation{Conflict: []string{"y"}})),
		newTC(bin, "other", withIsolation(extensiontests.Isolation{Conflict: []string{"y"}})),
	}, nil, "s")

	var mu sync.Mutex
	active := map[string]bool{}
	overlap := false
	runner := runnerFunc(func(_ context.Context, u *testUnit) {
		mu.Lock()
		active[u.Name] = true
		if active["other"] && active["[sig-a] Group g"] {
			overlap = true
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		delete(active, u.Name)
		mu.Unlock()
	})
	execute(context.Background(), runner, units, 3)
	if overlap {
		t.Error("a test conflicting with a member ran while the group was running")
	}
}

type runnerFunc func(context.Context, *testUnit)

func (f runnerFunc) RunUnit(ctx context.Context, u *testUnit) { f(ctx, u) }
