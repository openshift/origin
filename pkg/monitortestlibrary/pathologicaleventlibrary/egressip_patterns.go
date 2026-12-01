package pathologicaleventlibrary

import (
	"regexp"
	"time"

	v1 "github.com/openshift/api/config/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
)

var egressIPLifecycleTestNames = sets.New[string](
	"[Feature:EgressIP][FeatureGate:EgressIPNodeSelector][ovn-kubernetes-ote][sig-network] e2e egress IP validation on network of type Cluster Default [Primary EgressIP] egressNodeSelector lifecycle [Serial][Suite:ovn-kubernetes/conformance/serial]",
	"[Feature:EgressIP][Feature:NetworkSegmentation][FeatureGate:EgressIPNodeSelector][ovn-kubernetes-ote][sig-network] e2e egress IP validation on network of type IPv4 L2 role primary [Primary EgressIP] egressNodeSelector lifecycle [Serial][Suite:ovn-kubernetes/conformance/serial]",
	"[Feature:EgressIP][Feature:NetworkSegmentation][FeatureGate:EgressIPNodeSelector][ovn-kubernetes-ote][sig-network] e2e egress IP validation on network of type IPv4 L3 role primary [Primary EgressIP] egressNodeSelector lifecycle [Serial][Suite:ovn-kubernetes/conformance/serial]",
	"[Feature:EgressIP][Feature:NetworkSegmentation][FeatureGate:EgressIPNodeSelector][ovn-kubernetes-ote][sig-network] e2e egress IP validation on network of type IPv6 L2 role primary [Primary EgressIP] egressNodeSelector lifecycle [Serial][Suite:ovn-kubernetes/conformance/serial]",
	"[Feature:EgressIP][Feature:NetworkSegmentation][FeatureGate:EgressIPNodeSelector][ovn-kubernetes-ote][sig-network] e2e egress IP validation on network of type IPv6 L3 role primary [Primary EgressIP] egressNodeSelector lifecycle [Serial][Suite:ovn-kubernetes/conformance/serial]",
)

func newEgressIPLifecycleUnassignedMatchers(finalIntervals monitorapi.Intervals) []EventMatcher {
	windows := eligibleWindows(finalIntervals, egressIPLifecycleTestNames, 0)
	if len(windows) == 0 {
		return nil
	}
	eipA := map[monitorapi.LocatorKey]*regexp.Regexp{
		monitorapi.LocatorKey("egressip"): regexp.MustCompile(`^egressip-ens-lifecycle-a$`),
	}
	var matchers []EventMatcher
	for _, delegate := range []*SimplePathologicalEventMatcher{
		{
			name:               "EgressIPLifecycleUnassignedRequest",
			locatorKeyRegexes:  eipA,
			messageReasonRegex: regexp.MustCompile(`^UnassignedRequest$`),
			messageHumanRegex:  regexp.MustCompile(`^Not all egress IPs for EgressIP: egressip-ens-lifecycle-a could be assigned, please tag more nodes$`),
		},
		{
			name:               "EgressIPLifecycleNoMatchingNodeFound",
			locatorKeyRegexes:  eipA,
			messageReasonRegex: regexp.MustCompile(`^NoMatchingNodeFound$`),
			messageHumanRegex:  regexp.MustCompile(`^No matching nodes found, which can host any of the egress IPs: \[[0-9A-Fa-f.:]+( [0-9A-Fa-f.:]+)*\] for object EgressIP: egressip-ens-lifecycle-a$`),
		},
	} {
		matcher := &egressIPLifecycleEventMatcher{
			delegate:                     delegate,
			windows:                      windows,
			seriesObservedOutsideWindows: sets.New[string](),
		}
		for _, i := range finalIntervals {
			if i.Source == monitorapi.SourceKubeEvent && delegate.Matches(i) && !matcher.occurrencesWithinWindows(i) {
				matcher.seriesObservedOutsideWindows.Insert(egressIPEventSeries(i))
			}
		}
		matchers = append(matchers, matcher)
	}
	return matchers
}

type egressIPLifecycleEventMatcher struct {
	delegate                     *SimplePathologicalEventMatcher
	windows                      monitorapi.Intervals
	seriesObservedOutsideWindows sets.Set[string]
}

func (m *egressIPLifecycleEventMatcher) Name() string {
	return m.delegate.Name()
}

func (m *egressIPLifecycleEventMatcher) Matches(i monitorapi.Interval) bool {
	return m.delegate.Matches(i)
}

func (m *egressIPLifecycleEventMatcher) Allows(i monitorapi.Interval, topology v1.TopologyMode) bool {
	return !m.seriesObservedOutsideWindows.Has(egressIPEventSeries(i)) &&
		m.delegate.Allows(i, topology) && m.occurrencesWithinWindows(i)
}

func (m *egressIPLifecycleEventMatcher) occurrencesWithinWindows(i monitorapi.Interval) bool {
	first, err := time.Parse(time.RFC3339, i.Message.Annotations["firstTimestamp"])
	return err == nil && m.withinWindow(first) && m.withinWindow(i.From)
}

func egressIPEventSeries(i monitorapi.Interval) string {
	return i.Message.HumanMessage + "\n" + i.Message.Annotations["firstTimestamp"]
}

func (m *egressIPLifecycleEventMatcher) withinWindow(occurrence time.Time) bool {
	for _, window := range m.windows {
		if !occurrence.Before(window.From) && !occurrence.Add(time.Second).After(window.To) {
			return true
		}
	}
	return false
}
