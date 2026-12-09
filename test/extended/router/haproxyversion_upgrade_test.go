package router

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/util/version"

	operatorv1 "github.com/openshift/api/operator/v1"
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

func TestParseHAProxyImageVersions(t *testing.T) {
	testCases := []struct {
		name     string
		cmds     []string
		expected []operatorv1.HAProxyVersion
	}{
		{
			name:     "no haproxy-image flag",
			cmds:     []string{"ingress-operator", "start", "--namespace", "openshift-ingress-operator"},
			expected: nil,
		},
		{
			name:     "single entry",
			cmds:     []string{"ingress-operator", "--haproxy-image", "2.8=$(HAPROXY_28_IMAGE)"},
			expected: []operatorv1.HAProxyVersion{"2.8"},
		},
		{
			name:     "one flag per version",
			cmds:     []string{"ingress-operator", "--haproxy-image", "2.8=$(HAPROXY_28_IMAGE)", "--haproxy-image", "3.2=$(HAPROXY_32_IMAGE)"},
			expected: []operatorv1.HAProxyVersion{"2.8", "3.2"},
		},
		{
			name:     "comma-separated list in a single flag",
			cmds:     []string{"ingress-operator", "--haproxy-image", "2.8=$(HAPROXY_28_IMAGE),3.2=$(HAPROXY_32_IMAGE)"},
			expected: []operatorv1.HAProxyVersion{"2.8", "3.2"},
		},
		{
			name:     "mixed list and repeated flag",
			cmds:     []string{"--haproxy-image", "2.8=$(HAPROXY_28_IMAGE),3.2=$(HAPROXY_32_IMAGE)", "--haproxy-image", "3.4=$(HAPROXY_34_IMAGE)"},
			expected: []operatorv1.HAProxyVersion{"2.8", "3.2", "3.4"},
		},
		{
			name:     "spaces and empty entries are ignored",
			cmds:     []string{"--haproxy-image", " 2.8=$(HAPROXY_28_IMAGE), ,3.2=$(HAPROXY_32_IMAGE),"},
			expected: []operatorv1.HAProxyVersion{"2.8", "3.2"},
		},
		{
			name:     "flag without value",
			cmds:     []string{"ingress-operator", "--haproxy-image"},
			expected: nil,
		},
		{
			name:     "single entry single argument",
			cmds:     []string{"ingress-operator", "--haproxy-image=2.8=$(HAPROXY_28_IMAGE)"},
			expected: []operatorv1.HAProxyVersion{"2.8"},
		},
		{
			name:     "mixed list and repeated flag single argument",
			cmds:     []string{"--haproxy-image=2.8=$(HAPROXY_28_IMAGE),3.2=$(HAPROXY_32_IMAGE)", "--haproxy-image=3.4=$(HAPROXY_34_IMAGE)"},
			expected: []operatorv1.HAProxyVersion{"2.8", "3.2", "3.4"},
		},
		{
			name:     "flags sharing the prefix are ignored",
			cmds:     []string{"--haproxy-images=foo", "--haproxy-image-pull-policy", "Always", "--haproxy-image=3.2=$(HAPROXY_32_IMAGE)"},
			expected: []operatorv1.HAProxyVersion{"3.2"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if actual := parseHAProxyImageVersions(tc.cmds); !slices.Equal(actual, tc.expected) {
				t.Fatalf("parseHAProxyImageVersions(%q) = %v, expected %v", tc.cmds, actual, tc.expected)
			}
		})
	}
}
