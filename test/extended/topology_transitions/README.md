# Topology transition suites

These suites cover SNO to compact HA and standalone infrastructure
SingleReplica to HA on platform `None`. Enable the
`MutableTopology` feature gate. The cluster needs the API and CCO code that
reports `Infrastructure.status.topologyTransitionStatus`. The `oc` binary on
`PATH` must provide `oc adm transition topology`; the standalone path requires
an `oc` that accepts `--infrastructure` without `--control-plane`.

Set all six variables before running a suite (this example selects SNO to compact HA):

```bash
export TARGET_CONTROL_PLANE_TOPOLOGY=HighlyAvailable
export TARGET_INFRASTRUCTURE_TOPOLOGY=HighlyAvailable
export TARGET_CONTROL_PLANE_NODES=3
export TARGET_COMPUTE_NODES=0
export TARGET_ARBITER_NODES=0
export TARGET_CONTROL_PLANE_NODES_SCHEDULABLE=3
```

| Variable | Meaning |
| --- | --- |
| `TARGET_CONTROL_PLANE_TOPOLOGY` | Target control-plane topology |
| `TARGET_INFRASTRUCTURE_TOPOLOGY` | Target infrastructure topology |
| `TARGET_CONTROL_PLANE_NODES` | Exact number of control-plane nodes, excluding arbiters |
| `TARGET_COMPUTE_NODES` | Exact number of worker nodes, excluding control-plane and arbiter nodes |
| `TARGET_ARBITER_NODES` | Exact number of arbiter nodes |
| `TARGET_CONTROL_PLANE_NODES_SCHEDULABLE` | Exact number of ready, uncordoned control-plane nodes with the worker role |

Counts are required non-negative integers. Zero means exactly zero.
The schedulable count cannot exceed the control-plane count.

## SNO to compact HA workflow

1. Install SNO on platform `None` with `MutableTopology` enabled.
2. Run the preflight suite on the single-node cluster:

   ```bash
   ./openshift-tests run openshift/topology-transitions/preflight
   ```

   It waits for a current `TopologyTransitionsEvaluated=True` report and finds
   the entry by source and target topology. It passes when availability is
   `False` with reason `PreflightCheckFailed`, these five checks fail, and all
   remaining checks pass:

   - `ControlPlaneNodeCountSatisfied`
   - `ControlPlaneNodesSchedulable`
   - `ControlPlaneNodesReady`
   - `ControlPlaneNodesAreWorkers`
   - `EtcdVotingMembersSatisfied`

   It checks that only one node and one voting member exist. It makes no
   transition request, changes no nodes, and checks that the Infrastructure
   spec stays unchanged. It runs serially with stable monitoring and a
   45-minute limit.

3. Provision and join two more control-plane nodes. Node provisioning happens
   outside origin. All three nodes must be ready, uncordoned workers.
4. Run the transition suite:

   ```bash
   ./openshift-tests run openshift/topology-transitions
   ```

   It waits for passing preflight checks, creates and checks a baseline
   workload, checks exact target node counts, then runs:

   ```bash
   OC_ENABLE_CMD_TRANSITION_TOPOLOGY=true oc adm transition topology \
     --control-plane="$TARGET_CONTROL_PLANE_TOPOLOGY" \
     --infrastructure="$TARGET_INFRASTRUCTURE_TOPOLOGY" \
     --confirm
   ```

   The CLI call has a five-minute limit. It requires both requested topologies
   in spec and `TopologyTransitionCompleted=True` for the current request,
   both target topologies, settled operators, exact node counts, healthy etcd
   with the expected voting members, and a ready baseline workload. It then
   creates a DaemonSet and requires a ready pod on every target node. It runs
   serially with disruptive monitoring and a 195-minute limit. The transition
   is one-way. A changed request or a current evaluation with missing or
   duplicate transition entries fails immediately.

Each suite fails on missing or invalid configuration and selects only its own
tests. To list tests without running them:

```bash
./openshift-tests run openshift/topology-transitions/preflight --dry-run
./openshift-tests run openshift/topology-transitions --dry-run
# Use the standalone fixture variables below for recovery test discovery.
./openshift-tests run openshift/topology-transitions/recovery --dry-run
```

## Standalone infrastructure transition workflow

Provide a platform `None` fixture with an already HA control plane, observed
SingleReplica infrastructure topology, and no pending topology request. It
needs three dedicated control-plane nodes, two Ready and schedulable dedicated
workers, no arbiters, and the registry configured for one replica. Fixture
provisioning and feature-gate setup take place outside Origin. Provisioning
must ensure no control-plane node carries the worker role: the schedulable
count below does not include cordoned or NotReady nodes.

Use the same target topology and control-plane/arbiter counts as above, but
change these two values before running any of the three suites:

```bash
export TARGET_COMPUTE_NODES=2
export TARGET_CONTROL_PLANE_NODES_SCHEDULABLE=0
```

Run the preflight suite first. It requires a current, passing report for the
standalone transition and leaves topology intent unchanged. Run the transition
suite on the same source fixture. It requests only infrastructure HA through
`oc adm transition topology --infrastructure=HighlyAvailable --confirm`.
It checks that the control-plane intent and observed topology stay unchanged,
that the control-plane node UIDs and voting etcd member identities match before
and after, and that the new request completes. It also checks that the default
router, platform Prometheus, and Alertmanager each have one Ready replica before
the transition and two afterward. Console must have two Ready replicas in both
states because it follows the already HA control plane on this fixture. Use a
fresh fixture for each consuming run.

## Add a transition type

Add an entry to `transitionDefinitions` in `transition_definitions.go`:

- `Name`: a label for test progress messages.
- `Source`: both source topology values.
- `Target`: both target topology values.
- `SourcePlatform`: optional source platform type; empty matches any platform.
- `SourceNodes`: exact node counts expected during the preflight suite.
- `TargetNodes`: exact node counts supported for the target topology.
- `ExpectedPreflightChecks`: each named check's expected preflight result (`true` or `false`).

The suites pick one definition from the live source state and the configured
target topology and node counts. Missing or duplicate matches fail the test.
The preflight suite uses that definition's node counts and check results. Its expected etcd
voting count is the source control-plane count plus the arbiter count.
Availability must be false if any expected check fails, and true otherwise.
Checks absent from the map must pass. The main suite requires all checks to pass
before it makes the request. Target node counts come from the lane variables above
and must match a supported definition before a suite can run. Recovery is
registered only for the standalone infrastructure target.

## Standalone infrastructure recovery workflow

The recovery case is only registered for the standalone settings. Use a
separate fresh standalone fixture. Run
`./openshift-tests run openshift/topology-transitions/recovery` in place of
`openshift/topology-transitions`. The recovery suite cordons one worker without
evicting workloads, waits for the worker readiness preflight check to fail,
and records one infrastructure-only request through the API to test controller
recovery. Blocked preflight rejection is covered separately by oc's
[`TestValidator_Validate_NotAvailable`](https://github.com/openshift/oc/blob/2f55121aecb29c388ce2f8a6aab1705d911c494a/pkg/cli/admin/transition/transition_test.go#L1502-L1541).
The suite verifies the request is blocked before changing the worker back,
then checks completion for the same request generation and unchanged
control-plane and voting etcd member identities. Cleanup restores only the
test's cordon. The completed topology is retained.
