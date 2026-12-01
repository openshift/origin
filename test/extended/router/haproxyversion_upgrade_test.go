package router

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/version"
)

func TestIsSingleMinorStep(t *testing.T) {
	testCases := []struct {
		name     string
		from, to string
		expected bool
	}{
		{name: "z-stream", from: "4.22.0", to: "4.22.3", expected: true},
		{name: "next minor", from: "4.21.5", to: "4.22.0", expected: true},
		{name: "skip minor", from: "4.20.0", to: "4.22.0", expected: false},
		{name: "4.21 to 5.0", from: "4.21.0", to: "5.0.0", expected: false},
		{name: "4.22 to 5.0", from: "4.22.0", to: "5.0.0", expected: true},
		{name: "4.22 to 5.1", from: "4.22.0", to: "5.1.0", expected: false},
		{name: "4.23 to 5.0", from: "4.23.0", to: "5.0.0", expected: false}, // invalid migration path
		{name: "4.23 to 5.1", from: "4.23.0", to: "5.1.0", expected: true},
		{name: "5.0 to 5.1", from: "5.0.0", to: "5.1.0", expected: true},
		{name: "5.0 to 5.2", from: "5.0.0", to: "5.2.0", expected: false},
		{name: "5.1 to 5.2", from: "5.1.0", to: "5.2.0", expected: true},
		{name: "unmapped major to x.0", from: "5.9.0", to: "6.0.0", expected: true},
		{name: "unmapped major to x.1", from: "5.9.0", to: "6.1.0", expected: false},
		{name: "two majors", from: "4.22.0", to: "6.0.0", expected: false},
		{name: "nightly pre-release", from: "4.22.0-0.nightly-multi-2026-11-24-090257", to: "5.1.0-0.nightly-2026-11-30-000000", expected: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			from := version.MustParseGeneric(tc.from)
			to := version.MustParseGeneric(tc.to)
			if actual := isSingleMinorStep(from, to); actual != tc.expected {
				t.Fatalf("isSingleMinorStep(%s, %s) = %v, expected %v", tc.from, tc.to, actual, tc.expected)
			}
		})
	}
}
