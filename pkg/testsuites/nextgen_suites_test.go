package testsuites

import (
	"slices"
	"testing"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"

	"github.com/openshift/origin/pkg/test/extensions/suitelabel"
)

// TestNextGenLifecycleSuitesSelectByLabel is the end-to-end proof that the
// "Next Generation Test Suites" design (openshift/enhancements#2080) is
// practical: a test opts into a suite with the suitelabel.Suites(...) decorator,
// and the statically registered suite selects it purely via its label-based CEL
// qualifier -- no "[Suite:...]" name substring involved.
//
// It builds one synthetic spec per lifecycle stage plus a stray legacy-style
// spec, then filters the real registered suites and asserts 1:1 membership.
func TestNextGenLifecycleSuitesSelectByLabel(t *testing.T) {
	spec := func(name string, suites ...string) *extensiontests.ExtensionTestSpec {
		return &extensiontests.ExtensionTestSpec{
			Name:   name,
			Source: "openshift:payload:origin",
			Labels: sets.New[string](suitelabel.Suites(suites...)...),
		}
	}

	allSpecs := extensiontests.ExtensionTestSpecs{
		spec("[sig-x] minimal test", "openshift/conformance/parallel/minimal"),
		spec("[sig-x] candidate test", "openshift/conformance/parallel/candidate-01"),
		spec("[sig-x] active test shard 1", "openshift/conformance/parallel/active-01"),
		spec("[sig-x] active test shard 2", "openshift/conformance/parallel/active-02"),
		spec("[sig-x] stable test", "openshift/conformance/parallel/stable-01"),
		// A test promoted candidate -> active keeps membership expressed purely
		// as a label; it should now match active, not candidate.
		spec("[sig-x] promoted test", "openshift/conformance/parallel/active-01"),
		// Legacy-style spec with the substring but no label: must NOT match the
		// next-gen label-based suites.
		{
			Name:   "[sig-x] legacy test [Suite:openshift/conformance/parallel/minimal]",
			Source: "openshift:payload:origin",
		},
	}

	tests := []struct {
		suiteName string
		want      []string
	}{
		{
			suiteName: "openshift/conformance/parallel/minimal",
			want:      []string{"[sig-x] minimal test"},
		},
		{
			suiteName: "openshift/conformance/parallel/candidate-01",
			want:      []string{"[sig-x] candidate test"},
		},
		{
			suiteName: "openshift/conformance/parallel/active-01",
			want:      []string{"[sig-x] active test shard 1", "[sig-x] promoted test"},
		},
		{
			suiteName: "openshift/conformance/parallel/active-02",
			want:      []string{"[sig-x] active test shard 2"},
		},
		{
			suiteName: "openshift/conformance/parallel/stable-01",
			want:      []string{"[sig-x] stable test"},
		},
	}

	suites := InternalTestSuites()
	for _, tc := range tests {
		t.Run(tc.suiteName, func(t *testing.T) {
			suite := findSuite(suites, tc.suiteName)
			if suite == nil {
				t.Fatalf("suite %q is not registered", tc.suiteName)
			}

			filtered, err := allSpecs.Filter(suite.Qualifiers)
			if err != nil {
				t.Fatalf("filter failed for suite %q: %v", tc.suiteName, err)
			}

			got := []string{}
			for _, s := range filtered {
				got = append(got, s.Name)
			}
			slices.Sort(got)
			slices.Sort(tc.want)
			if !slices.Equal(got, tc.want) {
				t.Errorf("suite %q selected %v, want %v", tc.suiteName, got, tc.want)
			}
		})
	}
}
