package topology_transitions

import (
	"fmt"

	configv1 "github.com/openshift/api/config/v1"
)

// transitionDefinition describes a supported transition and the state expected
// before and after the transition.
type transitionDefinition struct {
	Name                    string
	Source                  configv1.TopologyState
	Target                  configv1.TopologyState
	SourcePlatform          configv1.PlatformType
	SourceNodes             nodeCounts
	TargetNodes             nodeCounts
	ExpectedPreflightChecks map[string]bool
}

var transitionDefinitions = []transitionDefinition{
	{
		Name: "SNO to compact HA",
		Source: configv1.TopologyState{
			ControlPlaneTopology:   configv1.SingleReplicaTopologyMode,
			InfrastructureTopology: configv1.SingleReplicaTopologyMode,
		},
		Target: configv1.TopologyState{
			ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
			InfrastructureTopology: configv1.HighlyAvailableTopologyMode,
		},
		SourcePlatform: configv1.NonePlatformType,
		SourceNodes: nodeCounts{
			ControlPlaneNodes:            1,
			SchedulableControlPlaneNodes: 1,
		},
		TargetNodes: nodeCounts{
			ControlPlaneNodes:            3,
			SchedulableControlPlaneNodes: 3,
		},
		ExpectedPreflightChecks: map[string]bool{
			"ControlPlaneNodeCountSatisfied":    false,
			"ControlPlaneNodesSchedulable":      false,
			"ControlPlaneNodesReady":            false,
			"ControlPlaneNodesAreWorkers":       false,
			"EtcdVotingMembersSatisfied":        false,
			"InfrastructureNodeCountSatisfied":  true,
			"EtcdQuorumAvailable":               true,
			"EtcdNotProgressing":                true,
			"ClusterOperatorsStable":            true,
			"NoClusterVersionUpgradeInProgress": true,
		},
	},
	{
		Name: "infrastructure SingleReplica to HA",
		Source: configv1.TopologyState{
			ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
			InfrastructureTopology: configv1.SingleReplicaTopologyMode,
		},
		Target: configv1.TopologyState{
			ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
			InfrastructureTopology: configv1.HighlyAvailableTopologyMode,
		},
		SourcePlatform: configv1.NonePlatformType,
		SourceNodes:    nodeCounts{ControlPlaneNodes: 3, ComputeNodes: 2},
		TargetNodes:    nodeCounts{ControlPlaneNodes: 3, ComputeNodes: 2},
		ExpectedPreflightChecks: map[string]bool{
			"WorkerCapableNodeCountSatisfied":   true,
			"WorkerCapableNodesReady":           true,
			"ClusterOperatorsStable":            true,
			"NoClusterVersionUpgradeInProgress": true,
		},
	},
}

// topologyRequest sends only changing topology dimensions. The expected intent
// retains any existing spec value for a dimension the CLI does not change.
func (definition transitionDefinition) topologyRequest(before configv1.InfrastructureSpec) ([]string, configv1.TopologyState) {
	expected := topologyIntent(before)
	var args []string
	if definition.Source.ControlPlaneTopology != definition.Target.ControlPlaneTopology {
		expected.ControlPlaneTopology = definition.Target.ControlPlaneTopology
		args = append(args, "--control-plane="+string(expected.ControlPlaneTopology))
	}
	if definition.Source.InfrastructureTopology != definition.Target.InfrastructureTopology {
		expected.InfrastructureTopology = definition.Target.InfrastructureTopology
		args = append(args, "--infrastructure="+string(expected.InfrastructureTopology))
	}
	return append(args, "--confirm"), expected
}

func topologyIntent(spec configv1.InfrastructureSpec) configv1.TopologyState {
	return configv1.TopologyState{
		ControlPlaneTopology:   spec.ControlPlaneTopology,
		InfrastructureTopology: spec.InfrastructureTopology,
	}
}

// isStandaloneInfrastructureTransition identifies the platform None transition
// that changes only infrastructure topology.
func (definition transitionDefinition) isStandaloneInfrastructureTransition() bool {
	return definition.SourcePlatform == configv1.NonePlatformType &&
		definition.Source.ControlPlaneTopology == configv1.HighlyAvailableTopologyMode &&
		definition.Target.ControlPlaneTopology == definition.Source.ControlPlaneTopology &&
		definition.Source.InfrastructureTopology == configv1.SingleReplicaTopologyMode &&
		definition.Target.InfrastructureTopology == configv1.HighlyAvailableTopologyMode
}

func (definition transitionDefinition) matchesSource(infra *configv1.Infrastructure) bool {
	if infra.Status.ControlPlaneTopology != definition.Source.ControlPlaneTopology ||
		infra.Status.InfrastructureTopology != definition.Source.InfrastructureTopology {
		return false
	}
	if definition.SourcePlatform != "" {
		return infra.Status.PlatformStatus != nil && infra.Status.PlatformStatus.Type == definition.SourcePlatform
	}

	return true
}

func supportsTarget(target transitionTarget) bool {
	for _, definition := range transitionDefinitions {
		if definition.Target == target.Topology && definition.TargetNodes == target.nodeCounts {
			return true
		}
	}

	return false
}

func selectTransitionDefinition(infra *configv1.Infrastructure, target transitionTarget) (*transitionDefinition, error) {
	var selected *transitionDefinition
	for i := range transitionDefinitions {
		definition := &transitionDefinitions[i]
		if definition.Target != target.Topology || definition.TargetNodes != target.nodeCounts || !definition.matchesSource(infra) {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("multiple transition definitions match the source and target: %q and %q", selected.Name, definition.Name)
		}

		selected = definition
	}
	if selected == nil {
		return nil, fmt.Errorf("no transition definition matches source control-plane=%s infrastructure=%s and target=%+v",
			infra.Status.ControlPlaneTopology, infra.Status.InfrastructureTopology, target)
	}

	return selected, nil
}
