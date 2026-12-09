package router

import (
	"slices"
	"testing"

	operatorv1 "github.com/openshift/api/operator/v1"
)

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
