package pathologicaleventlibrary

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	v1 "github.com/openshift/api/config/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
)

const (
	eipLifecycleA = "egressip-ens-lifecycle-a"

	eipLifecyclePrefix   = "[Feature:EgressIP][Feature:NetworkSegmentation][FeatureGate:EgressIPNodeSelector][ovn-kubernetes-ote][sig-network] e2e egress IP validation on network of type "
	eipLifecycleSuffix   = " [Primary EgressIP] egressNodeSelector lifecycle [Serial][Suite:ovn-kubernetes/conformance/serial]"
	eipLifecycleIPv4L2   = eipLifecyclePrefix + "IPv4 L2 role primary" + eipLifecycleSuffix
	eipLifecycleIPv4L3   = eipLifecyclePrefix + "IPv4 L3 role primary" + eipLifecycleSuffix
	eipLifecycleIPv6L2   = eipLifecyclePrefix + "IPv6 L2 role primary" + eipLifecycleSuffix
	eipLifecycleIPv6L3   = eipLifecyclePrefix + "IPv6 L3 role primary" + eipLifecycleSuffix
	eipLifecycleDefault  = "[Feature:EgressIP][FeatureGate:EgressIPNodeSelector][ovn-kubernetes-ote][sig-network] e2e egress IP validation on network of type Cluster Default" + eipLifecycleSuffix
	eipBackwardCompatL2  = eipLifecyclePrefix + "IPv4 L2 role primary [Primary EgressIP] egressNodeSelector backward compatibility: legacy egress-assignable label [Serial][Suite:ovn-kubernetes/conformance/serial]"
	duplicateCoreJUnitID = "[sig-arch] events should not repeat pathologically"
)

func eipAt(clock string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, "2026-11-30T"+clock+"Z")
	if err != nil {
		panic(err)
	}
	return t
}

func eipTestInterval(name, status, from, to string) monitorapi.Interval {
	return monitorapi.Interval{
		Source: monitorapi.SourceE2ETest,
		Condition: monitorapi.Condition{
			Locator: monitorapi.NewLocator().E2ETest(name),
			Message: monitorapi.Message{
				Annotations: map[monitorapi.AnnotationKey]string{monitorapi.AnnotationStatus: status},
			},
		},
		From: eipAt(from),
		To:   eipAt(to),
	}
}

func eipLifecycleRuns() monitorapi.Intervals {
	return monitorapi.Intervals{
		eipTestInterval(eipLifecycleIPv4L2, "Passed", "15:07:26.400", "15:09:16.300"),
		eipTestInterval(eipLifecycleDefault, "Passed", "15:09:47.200", "15:11:35"),
		eipTestInterval(eipLifecycleIPv6L2, "Skipped", "15:11:35.600", "15:11:37.100"),
		eipTestInterval(eipBackwardCompatL2, "Passed", "15:12:00", "15:15:00"),
		eipTestInterval(eipLifecycleIPv4L3, "Passed", "15:15:55.700", "15:17:47.500"),
		eipTestInterval(eipLifecycleIPv6L3, "Failed", "15:20:00", "15:22:00"),
	}
}

func eipEvent(name, reason, message string, count int, first, latest string) monitorapi.Interval {
	return monitorapi.Interval{
		Source: monitorapi.SourceKubeEvent,
		Condition: monitorapi.Condition{
			Level: monitorapi.Warning,
			Locator: monitorapi.Locator{
				Type: monitorapi.LocatorTypeKind,
				Keys: map[monitorapi.LocatorKey]string{monitorapi.LocatorKey("egressip"): name},
			},
			Message: monitorapi.Message{
				Reason:       monitorapi.IntervalReason(reason),
				HumanMessage: message,
				Annotations: map[monitorapi.AnnotationKey]string{
					monitorapi.AnnotationCount:    strconv.Itoa(count),
					monitorapi.AnnotationEventUID: name + "/" + reason + "/" + message,
					"firstTimestamp":              eipAt(first).Format(time.RFC3339),
					"lastTimestamp":               eipAt(latest).Format(time.RFC3339),
				},
			},
		},
		From: eipAt(latest),
		To:   eipAt(latest).Add(time.Second),
	}
}

func withoutAnnotation(i monitorapi.Interval, key monitorapi.AnnotationKey) monitorapi.Interval {
	delete(i.Message.Annotations, key)
	return i
}

func withEventUID(i monitorapi.Interval, uid string) monitorapi.Interval {
	i.Message.Annotations[monitorapi.AnnotationEventUID] = uid
	return i
}

func eipUnassigned(name string) string {
	return fmt.Sprintf("Not all egress IPs for EgressIP: %s could be assigned, please tag more nodes", name)
}

func eipNoMatchingNodes(name string, egressIPs ...string) string {
	return fmt.Sprintf("No matching nodes found, which can host any of the egress IPs: %v for object EgressIP: %s", egressIPs, name)
}

func TestEgressIPLifecycleUnassignedAllowances(t *testing.T) {
	tests := []struct {
		name              string
		event             monitorapi.Interval
		expectedAllowName string
	}{
		{
			name:              "UnassignedRequest first seen in IPv4 L2 and last seen in IPv4 L3",
			event:             eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 24, "15:07:48", "15:16:18"),
			expectedAllowName: "EgressIPLifecycleUnassignedRequest",
		},
		{
			name:              "per-IP NoMatchingNodeFound first seen in IPv4 L2 and last seen in Cluster Default",
			event:             eipEvent(eipLifecycleA, "NoMatchingNodeFound", eipNoMatchingNodes(eipLifecycleA, "192.168.111.201"), 50, "15:07:48", "15:11:14"),
			expectedAllowName: "EgressIPLifecycleNoMatchingNodeFound",
		},
		{
			name:              "NoMatchingNodeFound for an IPv6 address within one run",
			event:             eipEvent(eipLifecycleA, "NoMatchingNodeFound", eipNoMatchingNodes(eipLifecycleA, "2001:db8::c8"), 21, "15:16:00", "15:17:30"),
			expectedAllowName: "EgressIPLifecycleNoMatchingNodeFound",
		},
		{
			name:              "NoMatchingNodeFound for both addresses",
			event:             eipEvent(eipLifecycleA, "NoMatchingNodeFound", eipNoMatchingNodes(eipLifecycleA, "10.0.0.201", "10.0.0.202"), 21, "15:07:48", "15:16:18"),
			expectedAllowName: "EgressIPLifecycleNoMatchingNodeFound",
		},
		{
			name:              "latest occurrence second ends exactly when the run ends",
			event:             eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 21, "15:07:48", "15:11:34"),
			expectedAllowName: "EgressIPLifecycleUnassignedRequest",
		},
		{
			name:              "existing no assignable nodes allowance is unchanged",
			event:             eipEvent(eipLifecycleA, "NoMatchingNodeFound", "no assignable nodes for EgressIP: egressip-ens-lifecycle-a, ensure at least one node matches the egressNodeSelector", 23, "15:05:00", "15:30:00"),
			expectedAllowName: "EgressIPNoMatchingNodeFound",
		},
		{
			name:  "latest occurrence between lifecycle runs",
			event: eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 21, "15:07:48", "15:09:30"),
		},
		{
			name:  "latest occurrence second extends past the end of the run",
			event: eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 21, "15:07:48", "15:11:35"),
		},
		{
			name:  "first occurrence second starts before the run",
			event: eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 21, "15:07:26", "15:16:18"),
		},
		{
			name:  "first occurrence before any lifecycle run",
			event: eipEvent(eipLifecycleA, "NoMatchingNodeFound", eipNoMatchingNodes(eipLifecycleA, "192.168.111.201"), 50, "15:05:00", "15:11:14"),
		},
		{
			name:  "latest occurrence during another EgressIP test",
			event: eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 21, "15:07:48", "15:13:00"),
		},
		{
			name:  "latest occurrence during a failed lifecycle run",
			event: eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 30, "15:07:48", "15:21:00"),
		},
		{
			name:  "missing firstTimestamp",
			event: withoutAnnotation(eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 24, "15:07:48", "15:16:18"), "firstTimestamp"),
		},
		{
			name:  "another EgressIP object from the lifecycle test",
			event: eipEvent("egressip-ens-lifecycle-b", "UnassignedRequest", eipUnassigned("egressip-ens-lifecycle-b"), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "lifecycle-a message on another EgressIP object",
			event: eipEvent("egressip-ens-lifecycle-b", "UnassignedRequest", eipUnassigned(eipLifecycleA), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "EgressIP named by other EgressIP tests",
			event: eipEvent("egressip", "NoMatchingNodeFound", eipNoMatchingNodes("egressip", "10.0.0.201"), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "UnassignedRequest message with another reason",
			event: eipEvent(eipLifecycleA, "NoMatchingNodeFound", eipUnassigned(eipLifecycleA), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "UnassignedRequest reason with a suffix",
			event: eipEvent(eipLifecycleA, "UnassignedRequests", eipUnassigned(eipLifecycleA), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "UnassignedRequest reason with a prefix",
			event: eipEvent(eipLifecycleA, "XUnassignedRequest", eipUnassigned(eipLifecycleA), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "NoMatchingNodeFound reason with a prefix",
			event: eipEvent(eipLifecycleA, "XNoMatchingNodeFound", eipNoMatchingNodes(eipLifecycleA, "10.0.0.201"), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "NoMatchingNodeFound reason with a suffix",
			event: eipEvent(eipLifecycleA, "NoMatchingNodeFoundX", eipNoMatchingNodes(eipLifecycleA, "10.0.0.201"), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "another reason for the same object",
			event: eipEvent(eipLifecycleA, "UnsupportedRequest", `IP: "10.0.0.201" for EgressIP: egressip-ens-lifecycle-a is already allocated for EgressIP: egressip on node-1`, 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "UnassignedRequest message with a prefix",
			event: eipEvent(eipLifecycleA, "UnassignedRequest", "(combined from similar events): "+eipUnassigned(eipLifecycleA), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "UnassignedRequest message with a suffix",
			event: eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA)+" (2 times)", 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "NoMatchingNodeFound message with a prefix",
			event: eipEvent(eipLifecycleA, "NoMatchingNodeFound", "(combined from similar events): "+eipNoMatchingNodes(eipLifecycleA, "10.0.0.201"), 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "NoMatchingNodeFound message with a suffix",
			event: eipEvent(eipLifecycleA, "NoMatchingNodeFound", eipNoMatchingNodes(eipLifecycleA, "10.0.0.201")+" (2 times)", 24, "15:07:48", "15:16:18"),
		},
		{
			name:  "NoMatchingNodeFound with an empty address list",
			event: eipEvent(eipLifecycleA, "NoMatchingNodeFound", eipNoMatchingNodes(eipLifecycleA), 24, "15:07:48", "15:16:18"),
		},
	}

	registry := NewUniversalPathologicalEventMatchers(nil, eipLifecycleRuns())
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			allowed, matcher := registry.AllowedByAny(test.event, v1.HighlyAvailableTopologyMode)
			if test.expectedAllowName == "" {
				assert.False(t, allowed, "event must not be allowed, but %v allowed it", matcher)
				return
			}
			require.True(t, allowed, "event must be allowed")
			assert.Equal(t, test.expectedAllowName, matcher.Name())
		})
	}
}

func TestEgressIPLifecycleUnassignedAllowancesByTestRun(t *testing.T) {
	tests := []struct {
		name      string
		intervals monitorapi.Intervals
		allowed   bool
	}{
		{name: "Cluster Default lifecycle run", intervals: monitorapi.Intervals{eipTestInterval(eipLifecycleDefault, "Passed", "15:07:00", "15:09:00")}, allowed: true},
		{name: "IPv4 L2 lifecycle run", intervals: monitorapi.Intervals{eipTestInterval(eipLifecycleIPv4L2, "Passed", "15:07:00", "15:09:00")}, allowed: true},
		{name: "IPv4 L3 lifecycle run", intervals: monitorapi.Intervals{eipTestInterval(eipLifecycleIPv4L3, "Passed", "15:07:00", "15:09:00")}, allowed: true},
		{name: "IPv6 L2 lifecycle run", intervals: monitorapi.Intervals{eipTestInterval(eipLifecycleIPv6L2, "Passed", "15:07:00", "15:09:00")}, allowed: true},
		{name: "IPv6 L3 lifecycle run", intervals: monitorapi.Intervals{eipTestInterval(eipLifecycleIPv6L3, "Passed", "15:07:00", "15:09:00")}, allowed: true},
		{name: "no final intervals"},
		{name: "only another EgressIP test", intervals: monitorapi.Intervals{eipTestInterval(eipBackwardCompatL2, "Passed", "15:07:00", "15:09:00")}},
		{name: "only a failed lifecycle run", intervals: monitorapi.Intervals{eipTestInterval(eipLifecycleIPv4L2, "Failed", "15:07:00", "15:09:00")}},
		{name: "lifecycle name without its suite", intervals: monitorapi.Intervals{eipTestInterval(eipLifecyclePrefix+"IPv4 L2 role primary [Primary EgressIP] egressNodeSelector lifecycle [Serial]", "Passed", "15:07:00", "15:09:00")}},
	}
	event := eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 24, "15:07:48", "15:08:30")
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			registry := NewUniversalPathologicalEventMatchers(nil, test.intervals)
			allowed, _ := registry.AllowedByAny(event, v1.HighlyAvailableTopologyMode)
			assert.Equal(t, test.allowed, allowed)
			_, err := registry.GetMatcherByName("EgressIPLifecycleUnassignedRequest")
			assert.Equal(t, test.allowed, err == nil, "matcher registration")
		})
	}
}

func TestEgressIPLifecycleUnassignedAggregateAcrossVariants(t *testing.T) {
	observed := func(extra ...monitorapi.Interval) monitorapi.Intervals {
		return append(monitorapi.Intervals{
			eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 2, "15:07:48", "15:07:48"),
			eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 3, "15:07:48", "15:07:59"),
			eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 4, "15:07:48", "15:08:02"),
			eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 24, "15:07:48", "15:16:18"),
		}, extra...)
	}

	tests := []struct {
		name           string
		events         monitorapi.Intervals
		expectedOutput string
	}{
		{
			name:   "updates observed in IPv4 L2 then IPv4 L3",
			events: observed(),
		},
		{
			name:           "earlier update between lifecycle runs",
			events:         observed(eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 5, "15:07:48", "15:09:30")),
			expectedOutput: "event happened 24 times",
		},
		{
			name:           "later update after the lifecycle runs",
			events:         observed(eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 25, "15:07:48", "15:18:30")),
			expectedOutput: "event happened 25 times",
		},
		{
			name: "earlier update before the Event was recreated",
			events: append(monitorapi.Intervals{
				withEventUID(eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 5, "15:07:48", "15:09:30"), "expired"),
			}, observed()...),
			expectedOutput: "event happened 24 times",
		},
		{
			name:   "another Event series between lifecycle runs",
			events: observed(withEventUID(eipEvent(eipLifecycleA, "UnassignedRequest", eipUnassigned(eipLifecycleA), 3, "15:09:20", "15:09:30"), "other")),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			events := append(eipLifecycleRuns(), test.events...)
			evaluator := duplicateEventsEvaluator{registry: NewUniversalPathologicalEventMatchers(nil, events)}
			var found bool
			for _, junit := range evaluator.testDuplicatedCoreNamespaceEvents(events, nil) {
				if junit.Name != duplicateCoreJUnitID || junit.FailureOutput == nil {
					continue
				}
				found = true
				require.NotEmpty(t, test.expectedOutput, "unexpected failure: %s", junit.FailureOutput.Output)
				assert.Contains(t, junit.FailureOutput.Output, test.expectedOutput)
			}
			assert.Equal(t, test.expectedOutput != "", found, "failure presence")
		})
	}
}
