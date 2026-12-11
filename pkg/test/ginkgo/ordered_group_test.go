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

func groupMember(binary *extensions.TestBinary, name, groupID string, iso extensiontests.Isolation) *testCase {
	spec := &extensiontests.ExtensionTestSpec{Name: name, Labels: sets.New[string]()}
	spec.Resources.Isolation = iso
	if groupID != "" {
		spec.Group = extensiontests.NewGroup(groupID, "[sig-a] Group "+groupID, "ordered", nil)
	}
	return &testCase{
		name:    name,
		rawName: name,
		binary:  binary,
		spec:    &extensions.ExtensionTestSpec{ExtensionTestSpec: spec, Binary: binary},
	}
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
	none := extensiontests.Isolation{}

	tests := []struct {
		name    string
		input   func() []*testCase
		units   []string
		members map[string][]string
	}{
		{
			name: "ungrouped tests are one unit each",
			input: func() []*testCase {
				return []*testCase{groupMember(binA, "a", "", none), groupMember(binA, "b", "", none)}
			},
			units: []string{"a", "b"},
		},
		{
			name: "members form one unit at the position of the first member, named after the group",
			input: func() []*testCase {
				return []*testCase{
					groupMember(binA, "x", "", none),
					groupMember(binA, "g1 step 2", "g1", none),
					groupMember(binA, "y", "", none),
					groupMember(binA, "g1 step 1", "g1", none),
				}
			},
			units:   []string{"x", "[sig-a] Group g1", "y"},
			members: map[string][]string{"[sig-a] Group g1": {"g1 step 2", "g1 step 1"}},
		},
		{
			name: "the same group ID in different binaries is not one group",
			input: func() []*testCase {
				return []*testCase{groupMember(binA, "a1", "g", none), groupMember(binB, "b1", "g", none), groupMember(binA, "a2", "g", none)}
			},
			units:   []string{"[sig-a] Group g", "b1"},
			members: map[string][]string{"[sig-a] Group g": {"a1", "a2"}},
		},
		{
			name: "groups with the same display name but different IDs stay separate",
			input: func() []*testCase {
				a1, a2 := groupMember(binA, "a1", "g1", none), groupMember(binA, "a2", "g1", none)
				b1, b2 := groupMember(binA, "b1", "g2", none), groupMember(binA, "b2", "g2", none)
				b1.spec.Group.Name, b2.spec.Group.Name = "same", "same"
				a1.spec.Group.Name, a2.spec.Group.Name = "same", "same"
				return []*testCase{a1, b1, a2, b2}
			},
			units: []string{"same", "same"},
		},
		{
			name: "a group filtered down to one test is a singleton unit named after the test",
			input: func() []*testCase {
				return []*testCase{groupMember(binA, "g1 step 2", "g1", none)}
			},
			units: []string{"g1 step 2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			units, err := planUnits(tt.input(), nil, "openshift/conformance/parallel")
			if tt.name == "groups with the same display name but different IDs stay separate" {
				if len(units) == 2 && (!slices.Equal(memberNames(units[0]), []string{"a1", "a2"}) || !slices.Equal(memberNames(units[1]), []string{"b1", "b2"})) {
					t.Errorf("members = %v, %v", memberNames(units[0]), memberNames(units[1]))
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := unitNames(units); !slices.Equal(got, tt.units) {
				t.Fatalf("units = %v, want %v", got, tt.units)
			}
			for _, u := range units {
				if want, ok := tt.members[u.Name]; ok && !slices.Equal(memberNames(u), want) {
					t.Errorf("members of %q = %v, want %v", u.Name, memberNames(u), want)
				}
			}
		})
	}
}

func TestPlanUnitsMergesRequirements(t *testing.T) {
	bin := &extensions.TestBinary{}
	units, err := planUnits([]*testCase{
		groupMember(bin, "m1", "g", extensiontests.Isolation{Conflict: []string{"a", "b"}, Taint: []string{"t1"}, Toleration: []string{"x", "y"}}),
		groupMember(bin, "m2", "g", extensiontests.Isolation{Conflict: []string{"b", "c"}, Taint: []string{"t2"}, Toleration: []string{"y", "z"}}),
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
		m1 := groupMember(bin, "m1", "g", extensiontests.Isolation{})
		m2 := groupMember(bin, "m2 [Serial]", "g", extensiontests.Isolation{})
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

	m1 := groupMember(bin, "m1 [Serial]", "g", extensiontests.Isolation{})
	m2 := groupMember(bin, "m2", "g", extensiontests.Isolation{})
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
		groupMember(bin, "[sig-cli] Group step 1", "g", extensiontests.Isolation{}),
		groupMember(bin, "[sig-cli] Group oc adm must-gather step 2 [Late]", "g", extensiontests.Isolation{}),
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
		groupMember(bin, "m1", "g", extensiontests.Isolation{}),
		groupMember(bin, "m2 [Serial]", "g", extensiontests.Isolation{}),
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
			groupMember(bin, "g"+id+" one", id, extensiontests.Isolation{}),
			groupMember(bin, "g"+id+" two", id, extensiontests.Isolation{}))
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
		groupMember(bin, "m1", "g", extensiontests.Isolation{Conflict: []string{"c"}}),
		groupMember(bin, "m2", "g", extensiontests.Isolation{}),
		groupMember(bin, "solo", "", extensiontests.Isolation{}),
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
	solo := groupMember(bin, "solo", "", extensiontests.Isolation{})
	filtered := groupMember(bin, "filtered", "h", extensiontests.Isolation{}) // the rest of its group was filtered out
	g1, g2 := groupMember(bin, "g1", "g", extensiontests.Isolation{}), groupMember(bin, "g2", "g", extensiontests.Isolation{})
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
	solo := groupMember(bin, "solo", "", extensiontests.Isolation{})
	g1 := groupMember(bin, "g1", "g", extensiontests.Isolation{})
	g2 := groupMember(bin, "g2", "g", extensiontests.Isolation{})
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
			groupMember(bin, "m1", "g", extensiontests.Isolation{}),
			groupMember(bin, "m2", "g", extensiontests.Isolation{}),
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

func TestApplyResults(t *testing.T) {
	bin := &extensions.TestBinary{}
	tests := []*testCase{
		groupMember(bin, "m1", "g", extensiontests.Isolation{}),
		groupMember(bin, "m2", "g", extensiontests.Isolation{}),
		groupMember(bin, "m3", "g", extensiontests.Isolation{}),
	}
	rets := make([]*testRunResult, len(tests))
	for i, tc := range tests {
		rets[i] = &testRunResult{name: tc.name, testState: TestUnknown}
	}
	result := func(name string, r extensiontests.Result) *extensions.ExtensionTestResult {
		return &extensions.ExtensionTestResult{ExtensionTestResult: &extensiontests.ExtensionTestResult{Name: name, Result: r}}
	}
	// Results arrive in another order than the members; m3 has none.
	applyResults(tests, rets, []*extensions.ExtensionTestResult{result("m2", extensiontests.ResultSkipped), result("m1", extensiontests.ResultPassed)})

	want := []TestState{TestSucceeded, TestSkipped, TestFailed}
	for i, ret := range rets {
		if ret.testState != want[i] {
			t.Errorf("%s: state = %s, want %s", ret.name, ret.testState, want[i])
		}
	}
	if !strings.Contains(string(rets[2].testOutputBytes), "no result") {
		t.Errorf("missing result output = %q", rets[2].testOutputBytes)
	}
}

func TestGroupTimeoutAndCommandString(t *testing.T) {
	bin := &extensions.TestBinary{}
	m1 := groupMember(bin, "m1", "g", extensiontests.Isolation{})
	m2 := groupMember(bin, "m2", "g", extensiontests.Isolation{})
	m2.testTimeout = time.Hour
	units, _ := planUnits([]*testCase{m1, m2}, nil, "s")
	c := newCommandContext(nil, 15*time.Minute)

	if got := c.effectiveTimeout(units[0]); got != 75*time.Minute {
		t.Errorf("group timeout = %v, want 75m", got)
	}
	cmd := c.commandString(units[0])
	if !strings.Contains(cmd, `run-test --require-group -n "m1" -n "m2"`) {
		t.Errorf("command = %q", cmd)
	}
	single := c.commandString(singletonUnit(m1))
	if !strings.HasSuffix(single, `run-test "m1"`) || strings.Contains(single, "--require-group") {
		t.Errorf("singleton command = %q", single)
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
	none := extensiontests.Isolation{}
	units, _ := planUnits([]*testCase{
		groupMember(bin, "serial-first [Serial]", "", none),
		groupMember(bin, "g step 1", "g", none),
		groupMember(bin, "p1", "", none),
		groupMember(bin, "g step 2 [Serial]", "g", none), // makes the whole group serial
		groupMember(bin, "p2", "", none),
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
		groupMember(bin, "m1", "g", extensiontests.Isolation{Conflict: []string{"x"}}),
		groupMember(bin, "m2", "g", extensiontests.Isolation{Conflict: []string{"y"}}),
		groupMember(bin, "other", "", extensiontests.Isolation{Conflict: []string{"y"}}),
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
