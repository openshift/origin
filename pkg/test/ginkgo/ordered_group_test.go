package ginkgo

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"

	"github.com/openshift/origin/pkg/test/extensions"
)

// orderedTest builds a test; group is the OTE OrderedGroup, empty for none.
func orderedTest(name, source, group string, isolation extensiontests.Isolation) *testCase {
	return &testCase{name: name, spec: &extensions.ExtensionTestSpec{ExtensionTestSpec: &extensiontests.ExtensionTestSpec{
		Name:         name,
		Source:       source,
		OrderedGroup: group,
		Resources:    extensiontests.Resources{Isolation: isolation},
	}}}
}

func names(tests []*testCase) string {
	var out []string
	for _, t := range tests {
		out = append(out, t.name)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func TestHashSharderKeepsOrderedGroupsTogether(t *testing.T) {
	var all []*testCase
	for g := 0; g < 20; g++ {
		for i := 0; i < 5; i++ {
			all = append(all, orderedTest(fmt.Sprintf("g%d-step%d", g, i), "ext", fmt.Sprintf("group-%d", g), extensiontests.Isolation{}))
		}
	}
	// the same group location in another extension is a different group
	for i := 0; i < 5; i++ {
		all = append(all, orderedTest(fmt.Sprintf("other-step%d", i), "other-ext", "group-0", extensiontests.Isolation{}))
	}
	shardOf := map[string]int{}
	total := 0
	for shard := 1; shard <= 4; shard++ {
		selected, err := (&HashSharder{}).Shard(all, 4, shard)
		if err != nil {
			t.Fatal(err)
		}
		total += len(selected)
		for _, test := range selected {
			group := test.orderedGroup()
			if prev, ok := shardOf[group]; ok && prev != shard {
				t.Errorf("group %q is split between shards %d and %d", group, prev, shard)
			}
			shardOf[group] = shard
		}
	}
	if total != len(all) {
		t.Errorf("shards hold %d tests, want %d", total, len(all))
	}
	if len(shardOf) != 21 {
		t.Errorf("found %d groups, want 21", len(shardOf))
	}
}

func TestSplitTestsByGroupMovesWholeGroups(t *testing.T) {
	tests := []*testCase{
		orderedTest("g1 step1", "ext", "g1", extensiontests.Isolation{}),
		orderedTest("g1 step2 [Early]", "ext", "g1", extensiontests.Isolation{}),
		orderedTest("g2 step1", "ext", "g2", extensiontests.Isolation{}),
		orderedTest("plain [Early]", "ext", "", extensiontests.Isolation{}),
		orderedTest("plain", "ext", "", extensiontests.Isolation{}),
	}
	early, rest := splitTestsByGroup(tests, func(t *testCase) bool { return strings.Contains(t.name, "[Early]") })
	if got, want := names(early), "g1 step1,g1 step2 [Early],plain [Early]"; got != want {
		t.Errorf("early = %s, want %s", got, want)
	}
	if got, want := names(rest), "g2 step1,plain"; got != want {
		t.Errorf("rest = %s, want %s", got, want)
	}
}

func TestPlanNativeKeepsOrderedGroupsInOneRun(t *testing.T) {
	conflict := extensiontests.Isolation{Conflict: []string{"c"}}
	taint := extensiontests.Isolation{Taint: []string{"t"}}
	none := extensiontests.Isolation{}
	tests := []*testCase{
		orderedTest("serial-group step1", "ext", "sg", none),
		orderedTest("serial-group step2 [Serial]", "ext", "sg", none),
		orderedTest("conflict-group step1", "ext", "cg", none),
		orderedTest("conflict-group step2", "ext", "cg", conflict),
		orderedTest("taint-group step1", "ext", "tg", taint),
		orderedTest("taint-group step2", "ext", "tg", none),
		orderedTest("group step1", "ext", "g", none),
		orderedTest("group step2", "ext", "g", none),
		orderedTest("plain conflict", "ext", "", conflict),
		orderedTest("plain taint", "ext", "", taint),
		orderedTest("plain", "ext", "", none),
		orderedTest("plain [Serial]", "ext", "", none),
	}
	plan := planNative(tests, func(*testCase) bool { return true })

	if got, want := names(plan.parallel), "group step1,group step2,plain"; got != want {
		t.Errorf("parallel = %s, want %s", got, want)
	}
	if got, want := names(plan.legacy), "plain conflict"; got != want {
		t.Errorf("legacy = %s, want %s", got, want)
	}
	if got, want := names(plan.tainted), "plain taint"; got != want {
		t.Errorf("tainted = %s, want %s", got, want)
	}
	var isolated []string
	for _, group := range plan.isolatedGroups {
		isolated = append(isolated, names(group))
	}
	if got, want := strings.Join(isolated, " | "), "conflict-group step1,conflict-group step2 | taint-group step1,taint-group step2"; got != want {
		t.Errorf("isolatedGroups = %s, want %s", got, want)
	}
	if got, want := names(plan.serial), "plain [Serial],serial-group step1,serial-group step2 [Serial]"; got != want {
		t.Errorf("serial = %s, want %s", got, want)
	}
	if len(plan.legacySerial) != 0 {
		t.Errorf("legacySerial = %s, want none", names(plan.legacySerial))
	}
}
