package topology_transitions

import (
	"errors"
	"slices"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestSelectTransitionDefinition(t *testing.T) {
	ha, single := configv1.HighlyAvailableTopologyMode, configv1.SingleReplicaTopologyMode
	for _, tc := range []struct {
		name           string
		controlPlane   configv1.TopologyMode
		infrastructure configv1.TopologyMode
		platform       configv1.PlatformType
		counts         nodeCounts
		want           string
	}{
		{"compact", single, single, configv1.NonePlatformType, nodeCounts{ControlPlaneNodes: 3, SchedulableControlPlaneNodes: 3}, "SNO to compact HA"},
		{"infrastructure only", ha, single, configv1.NonePlatformType, nodeCounts{ControlPlaneNodes: 3, ComputeNodes: 2}, "infrastructure SingleReplica to HA"},
		{"unsupported platform", ha, single, configv1.AWSPlatformType, nodeCounts{ControlPlaneNodes: 3, ComputeNodes: 2}, ""},
		{"already HA", ha, ha, configv1.NonePlatformType, nodeCounts{ControlPlaneNodes: 3, ComputeNodes: 2}, ""},
		{"wrong node counts", ha, single, configv1.NonePlatformType, nodeCounts{ControlPlaneNodes: 3, ComputeNodes: 1}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			infra := &configv1.Infrastructure{Status: configv1.InfrastructureStatus{
				ControlPlaneTopology: tc.controlPlane, InfrastructureTopology: tc.infrastructure,
				PlatformStatus: &configv1.PlatformStatus{Type: tc.platform},
			}}
			target := transitionTarget{
				Topology:   configv1.TopologyState{ControlPlaneTopology: ha, InfrastructureTopology: ha},
				nodeCounts: tc.counts,
			}
			definition, err := selectTransitionDefinition(infra, target)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("unexpected matching transition: %q", definition.Name)
				}
				return
			}
			if !supportsTarget(target) {
				t.Fatalf("valid target not supported: %+v", target)
			}
			if err != nil {
				t.Fatal(err)
			}
			if definition.Name != tc.want {
				t.Fatalf("selected %q, want %q", definition.Name, tc.want)
			}
		})
	}
}

func TestTopologyRequest(t *testing.T) {
	ha := configv1.HighlyAvailableTopologyMode
	for _, tc := range []struct {
		name        string
		definition  string
		before      configv1.TopologyMode
		wantFlags   []string
		wantControl configv1.TopologyMode
	}{
		{"compact", "SNO to compact HA", configv1.SingleReplicaTopologyMode, []string{"--control-plane=HighlyAvailable", "--infrastructure=HighlyAvailable", "--confirm"}, ha},
		{"infrastructure with omitted control plane intent", "infrastructure SingleReplica to HA", "", []string{"--infrastructure=HighlyAvailable", "--confirm"}, ""},
		{"infrastructure with existing HA control plane intent", "infrastructure SingleReplica to HA", ha, []string{"--infrastructure=HighlyAvailable", "--confirm"}, ha},
	} {
		t.Run(tc.name, func(t *testing.T) {
			definition := definitionNamed(t, tc.definition)
			flags, intent := definition.topologyRequest(configv1.InfrastructureSpec{ControlPlaneTopology: tc.before})
			if !slices.Equal(flags, tc.wantFlags) {
				t.Errorf("flags = %v, want %v", flags, tc.wantFlags)
			}
			if intent.ControlPlaneTopology != tc.wantControl || intent.InfrastructureTopology != ha {
				t.Errorf("unexpected request intent: %+v", intent)
			}
		})
	}
}

func TestCheckInfrastructureTransitionCompleted(t *testing.T) {
	ha := configv1.HighlyAvailableTopologyMode
	definition := definitionNamed(t, "infrastructure SingleReplica to HA")
	original := &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{UID: "fixture", Generation: 2},
		Spec:       configv1.InfrastructureSpec{InfrastructureTopology: ha},
		Status: configv1.InfrastructureStatus{
			ControlPlaneTopology: ha, InfrastructureTopology: ha,
			TopologyTransitionStatus: configv1.TopologyTransitionStatus{Conditions: []metav1.Condition{{
				Type: configv1.TopologyTransitionCompletedConditionType, Status: metav1.ConditionTrue, ObservedGeneration: 2,
			}}},
		},
	}
	for _, tc := range []struct {
		name   string
		mutate func(*configv1.Infrastructure)
		want   string
		fatal  error
	}{
		{name: "complete current request"},
		{name: "stale completion", mutate: func(i *configv1.Infrastructure) { i.Status.TopologyTransitionStatus.Conditions[0].ObservedGeneration-- }, want: "Completed=True"},
		{name: "superseded request", mutate: func(i *configv1.Infrastructure) { i.Generation++ }, fatal: errTransitionRequestChanged},
		{name: "control plane intent added", mutate: func(i *configv1.Infrastructure) { i.Spec.ControlPlaneTopology = ha }, fatal: errTransitionRequestChanged},
		{name: "control plane topology changed", mutate: func(i *configv1.Infrastructure) { i.Status.ControlPlaneTopology = configv1.SingleReplicaTopologyMode }, fatal: errControlPlaneTopologyChanged},
		{name: "status did not reach HA", mutate: func(i *configv1.Infrastructure) { i.Status.InfrastructureTopology = configv1.SingleReplicaTopologyMode }, want: "both targets"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			infra := original.DeepCopy()
			if tc.mutate != nil {
				tc.mutate(infra)
			}
			err := checkTransitionCompleted(infra, original.UID, original.Generation, topologyIntent(original.Spec), definition)
			switch {
			case tc.fatal != nil:
				if !errors.Is(err, tc.fatal) {
					t.Fatalf("got %v, want %v", err, tc.fatal)
				}
			case tc.want != "":
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want error containing %q", err, tc.want)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestControlPlaneIdentityPreservation(t *testing.T) {
	before := controlPlaneSnapshot{nodes: map[string]types.UID{"master-0": "A"}, votingMember: map[uint64]string{101: "master-0"}}
	for _, tc := range []struct {
		name    string
		nodeUID types.UID
		member  uint64
		want    string
	}{
		{"same node and member", "A", 101, ""},
		{"replacement node with same name", "B", 101, "control-plane node"},
		{"replacement member with same name", "A", 102, "voting etcd member"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after := controlPlaneSnapshot{nodes: map[string]types.UID{"master-0": tc.nodeUID}, votingMember: map[uint64]string{tc.member: "master-0"}}
			err := after.checkUnchanged(before)
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
			if tc.want == "" && err != nil {
				t.Fatal(err)
			}
		})
	}
}

func definitionNamed(t *testing.T, name string) *transitionDefinition {
	t.Helper()
	for i := range transitionDefinitions {
		if transitionDefinitions[i].Name == name {
			return &transitionDefinitions[i]
		}
	}
	t.Fatalf("transition definition %q missing", name)
	return nil
}
