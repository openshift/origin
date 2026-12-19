package suitelabel

import (
	"slices"
	"testing"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"
)

// TestSuitesEmitsLabels verifies the author-facing decorator turns suite names
// into the reserved "suite:<name>" labels that flow into a test spec.
func TestSuitesEmitsLabels(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected []string
	}{
		{
			name:     "no suites",
			input:    nil,
			expected: []string{},
		},
		{
			name:  "single suite encodes path separators",
			input: []string{"openshift/conformance/parallel/candidate-01"},
			// '/' is encoded to '.' because Ginkgo forbids '/' in labels.
			expected: []string{"suite:openshift.conformance.parallel.candidate-01"},
		},
		{
			name: "multiple suites",
			input: []string{
				"openshift/conformance/parallel/active-02",
				"openshift/conformance/parallel/minimal",
			},
			expected: []string{
				"suite:openshift.conformance.parallel.active-02",
				"suite:openshift.conformance.parallel.minimal",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := []string(Suites(tc.input...))
			if !slices.Equal(got, tc.expected) {
				t.Errorf("Suites(%v) = %v, want %v", tc.input, got, tc.expected)
			}
		})
	}
}

// TestQualifierSelectsLabeledSpecs verifies the suite-registration side: the CEL
// produced by Qualifier selects exactly the specs that carry the matching label.
// This closes the loop with the decorator above using the real OTE CEL filter.
func TestQualifierSelectsLabeledSpecs(t *testing.T) {
	const candidate01 = "openshift/conformance/parallel/candidate-01"
	const active02 = "openshift/conformance/parallel/active-02"

	specs := extensiontests.ExtensionTestSpecs{
		{Name: "a in candidate-01", Labels: sets.New[string](Suites(candidate01)...)},
		{Name: "b in active-02", Labels: sets.New[string](Suites(active02)...)},
		{Name: "c in both", Labels: sets.New[string](Suites(candidate01, active02)...)},
		{Name: "d unlabeled", Labels: sets.New[string]()},
	}

	filtered, err := specs.Filter([]string{Qualifier(candidate01)})
	if err != nil {
		t.Fatalf("filter failed for %q: %v", Qualifier(candidate01), err)
	}

	gotNames := []string{}
	for _, s := range filtered {
		gotNames = append(gotNames, s.Name)
	}
	slices.Sort(gotNames)

	want := []string{"a in candidate-01", "c in both"}
	if !slices.Equal(gotNames, want) {
		t.Errorf("Qualifier(%q) selected %v, want %v", candidate01, gotNames, want)
	}
}
