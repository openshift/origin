package pathologicaleventlibrary

import (
	_ "embed"
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "github.com/openshift/api/config/v1"
	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllowedRepeatedEvents(t *testing.T) {
	tests := []struct {
		name    string
		locator monitorapi.Locator
		msg     monitorapi.Message
		// expectedAllowName is the name of the SimplePathologicalEventMatcher we expect to be returned as allowing this duplicated event.
		expectedAllowName string
		// expectedMatchName is the optional name of the SimplePathologicalEventMatcher we expect to be returned as matching this duplicated event.
		expectedMatchName string
		// topology is an optional topology to fake we're in
		topology v1.TopologyMode
	}{
		{
			name: "unhealthy e2e port forwarding pod readiness probe",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "e2e-port-forwarding-588",
					monitorapi.LocatorPodKey:       "pfpod",
					monitorapi.LocatorNodeKey:      "ci-op-g1d5csj7-b08f5-fgrqd-worker-b-xj89f",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Readiness probe failed: some error goes here").
				Reason("Unhealthy").Build(),
			expectedAllowName: "KubeletUnhealthyReadinessProbeFailed",
		},
		{
			name: "scc-test-3",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "e2e-test-scc-578l5",
					monitorapi.LocatorPodKey:       "test3",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("0/6 nodes are available: 3 node(s) didn't match Pod's node affinity/selector, 3 node(s) had taint {node-role.kubernetes.io/master: }, that the pod didn't tolerate.").
				Reason("FailedScheduling").Build(),
			expectedAllowName: "FailedScheduling",
		},
		{
			name: "non-root",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "e2e-security-context-test-6596",
					monitorapi.LocatorPodKey:       "explicit-root-uid",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Error: container's runAsUser breaks non-root policy (pod: \"explicit-root-uid_e2e-security-context-test-6596(22bf29d0-e546-4a15-8dd7-8acd9165c924)\", container: explicit-root-uid)").
				Reason("Failed").Build(),
			expectedAllowName: "E2ESecurityContextBreaksNonRootPolicy",
		},
		{
			name: "local-volume-failed-scheduling",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "e2e-persistent-local-volumes-test-7012",
					monitorapi.LocatorPodKey:       "pod-940713ce-7645-4d8c-bba0-5705350a5655",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("0/6 nodes are available: 1 node(s) had volume node affinity conflict, 2 node(s) didn't match Pod's node affinity/selector, 3 node(s) had taint {node-role.kubernetes.io/master: }, that the pod didn't tolerate. (2 times)").
				Reason("FailedScheduling").Build(),
			expectedAllowName: "FailedScheduling",
		},
		{
			name: "missing image",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "e2e-deployment-478",
					monitorapi.LocatorPodKey:       "webserver-deployment-795d758f88-fdr4d ",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Back-off pulling image \"webserver:404\"").
				Reason("BackOff").Build(),
			expectedAllowName: "E2EImagePullBackOff",
		},
		{
			name: "no match for missing image in core namespace ",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-controller-manager",
					monitorapi.LocatorPodKey:       "doesntmatter",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Back-off pulling image \"foobar\"").
				Reason("BackOff").Build(),
			expectedAllowName: "",
		},
		{
			name: "must-gather image pull backoff",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-must-gather-txc45",
					monitorapi.LocatorPodKey:       "must-gather-tv4tk",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Error: ImagePullBackOff").
				Reason("Failed").Build(),
			expectedAllowName: "MustGatherImagePullFailed",
		},
		{
			name: "must-gather image pull error",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-must-gather-cfpkb",
					monitorapi.LocatorPodKey:       "must-gather-nqmhx",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Error: ErrImagePull").
				Reason("Failed").Build(),
			expectedAllowName: "MustGatherImagePullFailed",
		},
		{
			name: "no match for image pull failed in core namespace",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-controller-manager",
					monitorapi.LocatorPodKey:       "doesntmatter",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Error: ImagePullBackOff").
				Reason("Failed").Build(),
			expectedAllowName: "",
		},
		{
			name: "port-forward",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "e2e-port-forwarding-588",
					monitorapi.LocatorPodKey:       "pfpod",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Readiness probe failed").
				Reason("Unhealthy").Build(),
			expectedAllowName: "KubeletUnhealthyReadinessProbeFailed",
		},
		{
			name: "container-probe",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "e2e-container-probe-3794",
					monitorapi.LocatorPodKey:       "test-webserver-3faa80d6-05f2-42a7-9846-099e8a4cf28c",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Readiness probe failed: Get \"http://10.131.0.54:81/\": dial tcp 10.131.0.54:81: connect: connection refused").
				Reason("Unhealthy").Build(),
			expectedAllowName: "KubeletUnhealthyReadinessProbeFailed",
		},
		{
			name: "failing-init-container",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "e2e-init-container-368",
					monitorapi.LocatorPodKey:       "pod-init-cb40ee55-e9c5-4c4b-b541-47cc018d9856",
					monitorapi.LocatorNodeKey:      "ci-op-ncxkp5gj-875d2-5jcfn-worker-c-pwf97",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Back-off restarting failed container").
				Reason("BackOff").Build(),
			expectedAllowName: "AllowBackOffRestartingFailedContainer",
		},
		{
			name: "pod sandbox matches but is not allowed to repeat pathologically",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "e2e-init-container-368",
					monitorapi.LocatorPodKey:       "pod-init-cb40ee55-e9c5-4c4b-b541-47cc018d9856",
					monitorapi.LocatorNodeKey:      "ci-op-ncxkp5gj-875d2-5jcfn-worker-c-pwf97",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Failed to create pod sandbox: rpc error: code = Unknown desc = failed to create pod network sandbox k8s_testpod_e2e-test-tuning-w8jbx_b37c6413-3851-48b6-9139-b2fa70f6dba9_0(f83d07e1222b7010b9c16a6c1b5d995119b14fcc7a65d0e5474f633149795b81): error adding pod e2e-test-tuning-w8jbx_testpod to CNI network \"multus-cni-network\": plugin type=\"multus-shim\" name=\"multus-cni-network\" failed (add): CmdAdd (shim): CNI request failed with status 400: SNIP").
				Reason("FailedCreatePodSandbox").Build(),
			expectedAllowName: "",
			expectedMatchName: "PodSandbox",
		},
		{
			name: "etcd readiness probe failure matches but is not allowed to repeat pathologically",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-etcd",
					monitorapi.LocatorPodKey:       "etcd-guard-ip-10-0-30-87.us-east-2.compute.internal",
				},
			},

			msg: monitorapi.NewMessage().HumanMessage("Readiness probe failed: Get \"https://10.0.30.87:9980/readyz\": net/http: request canceled (Client.Timeout exceeded while awaiting headers)").
				Reason("ProbeError").Build(),
			expectedAllowName: "",
			expectedMatchName: "EtcdReadinessProbeFailuresPerRevisionChange,KubeAPIServerProgressingDuringSingleNodeUpgrade",
		},
		{
			name: "multiple versions found probably in transition",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey:  "openshift-kube-scheduler-operator",
					monitorapi.LocatorDeploymentKey: "openshift-kube-scheduler-operator",
				},
			},

			msg: monitorapi.NewMessage().HumanMessage("multiple versions found, probably in transition: registry.build05.ci.openshift.org/ci-op-322dfkrq/stable-initial@sha256:c5a14ed931427603ac0cc4f342c59e9d63ed66ef4fa16f4c9c3a6ae7bc3307a7,registry.build05.ci.openshift.org/ci-op-322dfkrq/stable@sha256:c5a14ed931427603ac0cc4f342c59e9d63ed66ef4fa16f4c9c3a6ae7bc3307a7").
				Reason("MultipleVersions").Build(),
			expectedAllowName: "OperatorMultipleVersions",
		},
		{
			name: "pacemaker status collector cronjob successful create (KCM cronjob-controller)",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey:   "openshift-etcd",
					monitorapi.LocatorKey("cronjob"): "pacemaker-status-collector",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Created job pacemaker-status-collector-29035215").
				Reason("SuccessfulCreate").Build(),
			expectedAllowName: "PacemakerStatusCollectorCronJobEvents",
		},
		{
			name: "daemonset successful create from node scale up",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-cluster-csi-drivers",
					monitorapi.LocatorDaemonSetKey: "vmware-vsphere-csi-driver-node",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("(combined from similar events): Created pod: vmware-vsphere-csi-driver-node-dxbg7").
				Reason("SuccessfulCreate").WithAnnotation(monitorapi.AnnotationCount, "35").Build(),
			expectedAllowName: "DaemonSetSuccessfulCreate",
		},
		{
			name: "replicaset successful create is not allowed by daemonset matcher",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey:      "openshift-monitoring",
					monitorapi.LocatorKey("replicaset"): "prometheus-operator-5d8f7c9b4",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Created pod: prometheus-operator-5d8f7c9b4-abcde").
				Reason("SuccessfulCreate").WithAnnotation(monitorapi.AnnotationCount, "35").Build(),
			expectedAllowName: "",
		},
		{
			name: "NetworkNotReady with lowercase no from ocicni",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-multus",
					monitorapi.LocatorPodKey:       "network-metrics-daemon-4snn9",
					monitorapi.LocatorNodeKey:      "ip-10-0-124-97.us-west-1.compute.internal",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("network is not ready: container runtime network not ready: NetworkReady=false reason:NetworkPluginNotReady message:Network plugin returns error: no CNI configuration file in /etc/kubernetes/cni/net.d/. Has your network provider started?").
				Reason("NetworkNotReady").Build(),
			expectedAllowName: "NetworkNotReady",
		},
		{
			name: "NetworkNotReady with uppercase No",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-network-diagnostics",
					monitorapi.LocatorPodKey:       "network-check-target-pf5mx",
					monitorapi.LocatorNodeKey:      "ip-10-0-80-8.us-west-1.compute.internal",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("network is not ready: container runtime network not ready: NetworkReady=false reason:NetworkPluginNotReady message:Network plugin returns error: No CNI configuration file in /etc/kubernetes/cni/net.d/. Has your network provider started?").
				Reason("NetworkNotReady").Build(),
			expectedAllowName: "NetworkNotReady",
		},
		{
			// Guard pod is allowed unconditionally. Use a count well over the static
			// matcher's bound (50) so that even though the static matcher ^etcd- also
			// matches this locator, it cannot be the allower here; the guard matcher is.
			// This proves the guard allowance remains unconditional.
			name: "etcd readiness probe connection refused on guard pod is allowed unconditionally",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-etcd",
					monitorapi.LocatorPodKey:       "etcd-guard-ip-10-0-30-87.us-east-2.compute.internal",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Readiness probe error: Get \"https://10.0.30.87:9980/readyz\": dial tcp 10.0.30.87:9980: connect: connection refused").
				Reason("ProbeError").WithAnnotation(monitorapi.AnnotationCount, "500").Build(),
			expectedAllowName: "EtcdReadinessProbeError",
		},
		{
			name: "etcd readiness probe connection refused on static pod under threshold is allowed",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-etcd",
					monitorapi.LocatorPodKey:       "etcd-ip-10-0-53-242.us-east-2.compute.internal",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Readiness probe error: Get \"https://10.0.53.242:9980/readyz\": dial tcp 10.0.53.242:9980: connect: connection refused").
				Reason("ProbeError").WithAnnotation(monitorapi.AnnotationCount, "31").Build(),
			expectedAllowName: "EtcdStaticPodReadinessProbeError",
		},
		{
			name: "etcd readiness probe connection refused on static pod over threshold is NOT allowed",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-etcd",
					monitorapi.LocatorPodKey:       "etcd-ip-10-0-53-242.us-east-2.compute.internal",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Readiness probe error: Get \"https://10.0.53.242:9980/readyz\": dial tcp 10.0.53.242:9980: connect: connection refused").
				Reason("ProbeError").WithAnnotation(monitorapi.AnnotationCount, "200").Build(),
			expectedAllowName: "",
		},
		{
			name: "cluster-capi-operator upgradeable extractor backoff pulling a synthetic payload image",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-cluster-api-operator",
					monitorapi.LocatorPodKey:       "upgradeable-payload-images-extractor",
					monitorapi.LocatorNodeKey:      "ip-10-0-116-62.us-east-2.compute.internal",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Back-off pulling image \"example.com/test@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc\"").
				Reason("BackOff").Build(),
			expectedAllowName: "ClusterCAPIUpgradeablePreflightSyntheticPayloadBackOff",
		},
		{
			name: "cluster-capi-operator upgradeable extractor failed pulling a synthetic payload image",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-cluster-api-operator",
					monitorapi.LocatorPodKey:       "upgradeable-payload-images-extractor",
					monitorapi.LocatorNodeKey:      "ip-10-0-116-62.us-east-2.compute.internal",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Error: ImagePullBackOff").
				Reason("Failed").Build(),
			expectedAllowName: "ClusterCAPIUpgradeablePreflightSyntheticPayloadPullFailed",
		},
		{
			name: "cluster-capi-operator upgradeable extractor backoff pulling a real payload image is NOT allowed",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-cluster-api-operator",
					monitorapi.LocatorPodKey:       "upgradeable-payload-images-extractor",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Back-off pulling image \"quay.io/openshift-release-dev/ocp-release@sha256:0123456789abcdef\"").
				Reason("BackOff").Build(),
			expectedAllowName: "",
		},
		{
			name: "synthetic payload image backoff outside the cluster-capi-operator namespace is NOT allowed",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-etcd",
					monitorapi.LocatorPodKey:       "etcd-ip-10-0-116-62.us-east-2.compute.internal",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Back-off pulling image \"example.com/test@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc\"").
				Reason("BackOff").Build(),
			expectedAllowName: "",
		},
		{
			name: "image pull failure outside the cluster-capi-operator namespace is NOT allowed",
			locator: monitorapi.Locator{
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey: "openshift-controller-manager",
					monitorapi.LocatorPodKey:       "doesntmatter",
				},
			},
			msg: monitorapi.NewMessage().HumanMessage("Error: ImagePullBackOff").
				Reason("Failed").Build(),
			expectedAllowName: "",
		},
	}
	for _, test := range tests {
		registry := NewUpgradePathologicalEventMatchers(nil, nil)
		t.Run(test.name, func(t *testing.T) {
			i := monitorapi.Interval{
				Condition: monitorapi.Condition{
					Message: test.msg,
					Locator: test.locator,
				},
			}
			allowed, matchedAllowedDupe := registry.AllowedByAny(i, test.topology)

			// In some tests we also want to check that the matcher Matches, even if it doesn't
			// Allow the event to repeat pathologically:
			if test.expectedMatchName != "" {
				matches, matcher := registry.MatchesAny(i)
				assert.True(t, matches, "event should have matched")
				require.NotNil(t, matcher, "a matcher should have been returned")
				assert.Contains(t, test.expectedMatchName, matcher.Name(), "event was not matched by the correct matcher")
			}

			if test.expectedAllowName != "" {
				require.NotNil(t, matchedAllowedDupe, "an allowed dupe even should have been returned")
				assert.True(t, allowed, "duplicated event should have been allowed, but we matched: %s", matchedAllowedDupe.Name())
				assert.Equal(t, test.expectedAllowName, matchedAllowedDupe.Name(), "duplicated event was not allowed by the correct SimplePathologicalEventMatcher")
			} else {
				require.False(t, allowed, "duplicated event should not have been allowed")
				assert.Nil(t, matchedAllowedDupe, "duplicated event should not have been allowed by matcher")
			}
		})
	}

}

const (
	// ebsCSIDriverNotRegisteredFailedMount follows the kubelet event format for a CSI MountDevice
	// attempt made while the EBS CSI node plugin is not registered; the PVC name is synthetic.
	ebsCSIDriverNotRegisteredFailedMount        = `MountVolume.MountDevice failed for volume "pvc-0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" : kubernetes.io/csi: attacher.MountDevice failed to create newCsiDriverClient: driver name ebs.csi.aws.com not found in the list of registered CSI drivers`
	ebsCSIDriverNotRegisteredFailedMountMatcher = "SingleNodeEBSCSIDriverNotRegisteredFailedMount"
)

func TestSingleNodeUpgradePathologicalEventAllowances(t *testing.T) {
	const (
		consoleReadinessProbeError    = "Readiness probe error: Get \"https://10.128.0.18:8443/readyz\": dial tcp 10.128.0.18:8443: connect: connection refused\nbody: \n"
		machineAPIStartupProbeError   = "Startup probe error: Get \"http://10.128.0.56:9441/readyz\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)\nbody: \n"
		machineAPIStartupProbeFailed  = "Startup probe failed: Get \"http://10.128.0.56:9441/readyz\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)"
		packageServerInstallSucceeded = "install strategy completed with no errors"
		// Fixture built from the publicly observed SNO-upgrade monitor message (reason/ProbeError, HTTP
		// :9440/readyz followed by a connection-refused dial to the same address). The requested/dialed
		// address is normalized to a representative pod-network address (10.128.0.99); the pod names below
		// are representative deployment-shaped names taken from the public CI sample (replica-set hash plus
		// suffix), not sensitive host identifiers.
		compatibilityRequirementsReadinessProbeError = "Readiness probe error: Get \"http://10.128.0.99:9440/readyz\": dial tcp 10.128.0.99:9440: connect: connection refused\nbody: \n"
		compatibilityRequirementsNamespace           = "openshift-compatibility-requirements-operator"
		compatibilityRequirementsOperatorPod         = "compatibility-requirements-operator-86dbfd6999-kgvvq"
		compatibilityRequirementsControllersPod      = "compatibility-requirements-controllers-7b6cbb6f9-xhbk5"
	)

	packageServerEvent := func(namespace, csv, reason, message string, count int) monitorapi.Interval {
		return monitorapi.NewInterval(monitorapi.SourceKubeEvent, monitorapi.Info).
			Locator(monitorapi.Locator{
				Type: monitorapi.LocatorTypeKind,
				Keys: map[monitorapi.LocatorKey]string{
					monitorapi.LocatorNamespaceKey:                 namespace,
					monitorapi.LocatorKey("clusterserviceversion"): csv,
				},
			}).
			Message(monitorapi.NewMessage().
				Reason(monitorapi.IntervalReason(reason)).
				HumanMessage(message).
				WithAnnotation(monitorapi.AnnotationCount, fmt.Sprintf("%d", count))).
			BuildNow()
	}

	tests := []struct {
		name              string
		interval          monitorapi.Interval
		topology          v1.TopologyMode
		expectedAllowName string
		expectedMatchName string
	}{
		{
			name:              "allows observed console operator readiness probe on single replica",
			interval:          BuildTestDupeKubeEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "ProbeError", consoleReadinessProbeError, 21),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodeConsoleOperatorReadinessProbeError",
		},
		{
			name:     "rejects console operator readiness probe on highly available topology",
			interval: BuildTestDupeKubeEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "ProbeError", consoleReadinessProbeError, 21),
			topology: v1.HighlyAvailableTopologyMode,
		},
		{
			name:     "rejects console operator readiness probe in another namespace",
			interval: BuildTestDupeKubeEvent("openshift-console", "console-operator-75598d57fd-dq888", "ProbeError", consoleReadinessProbeError, 21),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects console operator readiness probe for another pod",
			interval: BuildTestDupeKubeEvent("openshift-console-operator", "console-operator", "ProbeError", consoleReadinessProbeError, 21),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects console operator readiness probe with another reason",
			interval: BuildTestDupeKubeEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "Unhealthy", consoleReadinessProbeError, 21),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects console operator readiness probe with another message",
			interval: BuildTestDupeKubeEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "ProbeError", "Readiness probe error: Get \"https://10.128.0.18:8443/healthz\": context deadline exceeded\nbody: \n", 21),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:              "allows unrelated console operator readiness failure through universal matcher",
			interval:          BuildTestDupeKubeEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "Unhealthy", "Readiness probe failed: HTTP probe failed with statuscode: 500", 21),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "KubeletUnhealthyReadinessProbeFailed",
		},
		{
			name:              "allows console operator backoff through universal matcher",
			interval:          BuildTestDupeKubeEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "BackOff", "Back-off restarting failed container console-operator in pod console-operator-75598d57fd-dq888", 21),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "AllowBackOffRestartingFailedContainer",
		},
		{
			name:     "rejects console operator readiness probe above bound",
			interval: BuildTestDupeKubeEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "ProbeError", consoleReadinessProbeError, singleNodeUpgradeProbeRepeatThreshold+1),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:              "allows observed machine API startup probe error on single replica",
			interval:          BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeError, 28),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodeMachineAPIStartupProbeError",
		},
		{
			name:              "allows observed machine API startup probe failure on single replica",
			interval:          BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "Unhealthy", machineAPIStartupProbeFailed, 28),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodeMachineAPIStartupProbeFailed",
		},
		{
			name:     "rejects machine API startup probe error on highly available topology",
			interval: BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeError, 28),
			topology: v1.HighlyAvailableTopologyMode,
		},
		{
			name:     "rejects machine API startup probe failure on highly available topology",
			interval: BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "Unhealthy", machineAPIStartupProbeFailed, 28),
			topology: v1.HighlyAvailableTopologyMode,
		},
		{
			name:     "rejects machine API startup probe in another namespace",
			interval: BuildTestDupeKubeEvent("openshift-machine-config-operator", "machine-api-controllers-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeError, 28),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects machine API startup probe for another pod",
			interval: BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-operator-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeError, 28),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects machine API startup probe error reason with failure message",
			interval: BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeFailed, 28),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects machine API startup probe failure reason with error message",
			interval: BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "Unhealthy", machineAPIStartupProbeError, 28),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:              "allows unrelated machine API readiness failure through universal matcher",
			interval:          BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "Unhealthy", "Readiness probe failed: HTTP probe failed with statuscode: 500", 21),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "KubeletUnhealthyReadinessProbeFailed",
		},
		{
			name:              "allows machine API backoff through universal matcher",
			interval:          BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "BackOff", "Back-off restarting failed container machine-api-controllers in pod machine-api-controllers-869c4d6f45-p74jx", 21),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "AllowBackOffRestartingFailedContainer",
		},
		{
			name:     "rejects machine API startup probe error above bound",
			interval: BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeError, singleNodeUpgradeProbeRepeatThreshold+1),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects machine API startup probe failure above bound",
			interval: BuildTestDupeKubeEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "Unhealthy", machineAPIStartupProbeFailed, singleNodeUpgradeProbeRepeatThreshold+1),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:              "allows observed packageserver success on single replica",
			interval:          packageServerEvent("openshift-operator-lifecycle-manager", "packageserver", "InstallSucceeded", packageServerInstallSucceeded, 55),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodePackageServerInstallSucceeded",
		},
		{
			name:     "rejects packageserver success on highly available topology",
			interval: packageServerEvent("openshift-operator-lifecycle-manager", "packageserver", "InstallSucceeded", packageServerInstallSucceeded, 55),
			topology: v1.HighlyAvailableTopologyMode,
		},
		{
			name:     "rejects packageserver success in another namespace",
			interval: packageServerEvent("openshift-marketplace", "packageserver", "InstallSucceeded", packageServerInstallSucceeded, 55),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects another CSV success event",
			interval: packageServerEvent("openshift-operator-lifecycle-manager", "other-operator", "InstallSucceeded", packageServerInstallSucceeded, 55),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects packageserver failure event",
			interval: packageServerEvent("openshift-operator-lifecycle-manager", "packageserver", "InstallFailed", "install strategy failed", 55),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects packageserver success with another message",
			interval: packageServerEvent("openshift-operator-lifecycle-manager", "packageserver", "InstallSucceeded", "install strategy completed with errors", 55),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects packageserver success above bound",
			interval: packageServerEvent("openshift-operator-lifecycle-manager", "packageserver", "InstallSucceeded", packageServerInstallSucceeded, singleNodeUpgradeInstallSucceededRepeatThreshold+1),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:              "allows compatibility-requirements operator readiness probe at observed operator max on single replica",
			interval:          BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsOperatorPod, "ProbeError", compatibilityRequirementsReadinessProbeError, 49),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodeCompatibilityRequirementsOperatorReadinessProbeError",
		},
		{
			name:              "allows compatibility-requirements controllers readiness probe at observed count 29 on single replica",
			interval:          BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", compatibilityRequirementsReadinessProbeError, 29),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodeCompatibilityRequirementsControllersReadinessProbeError",
		},
		{
			name:              "allows compatibility-requirements controllers readiness probe at observed count 30 on single replica",
			interval:          BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", compatibilityRequirementsReadinessProbeError, 30),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodeCompatibilityRequirementsControllersReadinessProbeError",
		},
		{
			name:              "allows compatibility-requirements controllers readiness probe at observed count 35 on single replica",
			interval:          BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", compatibilityRequirementsReadinessProbeError, 35),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodeCompatibilityRequirementsControllersReadinessProbeError",
		},
		{
			name:              "allows compatibility-requirements operator readiness probe at boundary 60 on single replica",
			interval:          BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsOperatorPod, "ProbeError", compatibilityRequirementsReadinessProbeError, singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodeCompatibilityRequirementsOperatorReadinessProbeError",
		},
		{
			name:              "allows compatibility-requirements controllers readiness probe at boundary 60 on single replica",
			interval:          BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", compatibilityRequirementsReadinessProbeError, singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "SingleNodeCompatibilityRequirementsControllersReadinessProbeError",
		},
		{
			name:     "rejects compatibility-requirements operator readiness probe above bound",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsOperatorPod, "ProbeError", compatibilityRequirementsReadinessProbeError, singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold+1),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements controllers readiness probe above bound",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", compatibilityRequirementsReadinessProbeError, singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold+1),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements operator readiness probe on highly available topology",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsOperatorPod, "ProbeError", compatibilityRequirementsReadinessProbeError, 30),
			topology: v1.HighlyAvailableTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements controllers readiness probe on highly available topology",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", compatibilityRequirementsReadinessProbeError, 30),
			topology: v1.HighlyAvailableTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements readiness probe in another namespace",
			interval: BuildTestDupeKubeEvent("openshift-compatibility-requirements", compatibilityRequirementsOperatorPod, "ProbeError", compatibilityRequirementsReadinessProbeError, 30),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements readiness probe for an unmanaged pod name",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, "compatibility-requirements-operator", "ProbeError", compatibilityRequirementsReadinessProbeError, 30),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements readiness probe with another reason",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsOperatorPod, "Unhealthy", compatibilityRequirementsReadinessProbeError, 30),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements readiness probe on another endpoint path",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", "Readiness probe error: Get \"http://10.128.0.99:9440/healthz\": dial tcp 10.128.0.99:9440: connect: connection refused\nbody: \n", 30),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements readiness probe on another port",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", "Readiness probe error: Get \"http://10.128.0.99:8443/readyz\": dial tcp 10.128.0.99:8443: connect: connection refused\nbody: \n", 30),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements readiness probe on https scheme",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", "Readiness probe error: Get \"https://10.128.0.99:9440/readyz\": dial tcp 10.128.0.99:9440: connect: connection refused\nbody: \n", 30),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements startup probe type variant",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", "Startup probe error: Get \"http://10.128.0.99:9440/readyz\": dial tcp 10.128.0.99:9440: connect: connection refused\nbody: \n", 30),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects compatibility-requirements readiness probe timeout error variant",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", "Readiness probe error: Get \"http://10.128.0.99:9440/readyz\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)\nbody: \n", 30),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			// Go RE2 cannot require the requested URL address and the dialed address to be equal; the
			// sameAddressProbeErrorMatcher wrapper enforces that, so a message that dials a different
			// address than it requested must be rejected.
			name:     "rejects compatibility-requirements readiness probe whose dial address differs from the requested address",
			interval: BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", "Readiness probe error: Get \"http://10.128.0.99:9440/readyz\": dial tcp 10.128.0.50:9440: connect: connection refused\nbody: \n", 30),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:              "allows unrelated compatibility-requirements readiness failure through universal matcher",
			interval:          BuildTestDupeKubeEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "Unhealthy", "Readiness probe failed: HTTP probe failed with statuscode: 500", 21),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: "KubeletUnhealthyReadinessProbeFailed",
		},
		{
			name:              "allows EBS CSI driver not registered FailedMount on prometheus-k8s-0 at 25 repeats on single replica",
			interval:          BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 25),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: ebsCSIDriverNotRegisteredFailedMountMatcher,
		},
		{
			name:              "allows EBS CSI driver not registered FailedMount on prometheus-k8s-1 at 25 repeats on single replica",
			interval:          BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-1", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 25),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: ebsCSIDriverNotRegisteredFailedMountMatcher,
		},
		{
			name:              "allows EBS CSI driver not registered FailedMount at bound 40 on single replica",
			interval:          BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-1", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 40),
			topology:          v1.SingleReplicaTopologyMode,
			expectedAllowName: ebsCSIDriverNotRegisteredFailedMountMatcher,
		},
		{
			name:     "rejects EBS CSI driver not registered FailedMount above bound 40",
			interval: BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 41),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:              "rejects EBS CSI driver not registered FailedMount on highly available topology",
			interval:          BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 25),
			topology:          v1.HighlyAvailableTopologyMode,
			expectedMatchName: ebsCSIDriverNotRegisteredFailedMountMatcher,
		},
		{
			name:              "rejects EBS CSI driver not registered FailedMount on unknown topology",
			interval:          BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 25),
			expectedMatchName: ebsCSIDriverNotRegisteredFailedMountMatcher,
		},
		{
			name:     "rejects FailedMount for another CSI driver",
			interval: BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount", strings.Replace(ebsCSIDriverNotRegisteredFailedMount, "ebs.csi.aws.com", "efs.csi.aws.com", 1), 25),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects EBS CSI FailedMount with wrong punctuation",
			interval: BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount", strings.Replace(ebsCSIDriverNotRegisteredFailedMount, "MountVolume.MountDevice", "MountVolume-MountDevice", 1), 25),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects EBS CSI driver not registered FailedMount in another namespace",
			interval: BuildTestDupeKubeEvent("openshift-user-workload-monitoring", "prometheus-k8s-0", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 25),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects EBS CSI driver not registered FailedMount for another pod",
			interval: BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-2", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 25),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name:     "rejects EBS CSI driver not registered message with another reason",
			interval: BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedAttachVolume", ebsCSIDriverNotRegisteredFailedMount, 25),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name: "rejects another EBS CSI FailedMount message",
			interval: BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount",
				`MountVolume.SetUp failed for volume "pvc-0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" : kubernetes.io/csi: mounter.SetUpAt failed to get CSI client: driver name ebs.csi.aws.com not found in the list of registered CSI drivers`, 25),
			topology: v1.SingleReplicaTopologyMode,
		},
		{
			name: "keeps no CNI pod sandbox event rejected",
			interval: BuildTestDupeKubeEvent("openshift-insights", "periodic-gathering-7rrt5-bx7ts", "FailedCreatePodSandBox",
				"Failed to create pod sandbox: rpc error: code = Unknown desc = failed to create pod network sandbox: no CNI configuration file in /etc/kubernetes/cni/net.d/. Has your network provider started?",
				DuplicateEventThreshold+1),
			topology:          v1.SingleReplicaTopologyMode,
			expectedMatchName: "PodSandbox",
		},
	}

	registry := NewUpgradePathologicalEventMatchers(nil, nil)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			allowed, matcher := registry.AllowedByAny(test.interval, test.topology)
			if test.expectedAllowName == "" {
				require.False(t, allowed)
				require.Nil(t, matcher)
			} else {
				require.True(t, allowed)
				require.NotNil(t, matcher)
				assert.Equal(t, test.expectedAllowName, matcher.Name())
			}

			if test.expectedMatchName != "" {
				matches, matched := registry.MatchesAny(test.interval)
				require.True(t, matches)
				require.NotNil(t, matched)
				assert.Equal(t, test.expectedMatchName, matched.Name())
			}
		})
	}
}

func TestSingleNodeUpgradeBoundedAllowancesTakePrecedenceOverOverlapMatchers(t *testing.T) {
	const (
		consoleReadinessProbeError   = "Readiness probe error: Get \"https://10.128.0.18:8443/readyz\": dial tcp 10.128.0.18:8443: connect: connection refused\nbody: \n"
		machineAPIStartupProbeError  = "Startup probe error: Get \"http://10.128.0.56:9441/readyz\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)\nbody: \n"
		machineAPIStartupProbeFailed = "Startup probe failed: Get \"http://10.128.0.56:9441/readyz\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)"

		compatibilityRequirementsReadinessProbeError = "Readiness probe error: Get \"http://10.128.0.99:9440/readyz\": dial tcp 10.128.0.99:9440: connect: connection refused\nbody: \n"
		compatibilityRequirementsNamespace           = "openshift-compatibility-requirements-operator"
		compatibilityRequirementsOperatorPod         = "compatibility-requirements-operator-86dbfd6999-kgvvq"
		compatibilityRequirementsControllersPod      = "compatibility-requirements-controllers-7b6cbb6f9-xhbk5"
	)

	eventTime := time.Unix(1728589300, 0)
	targetDown := monitorapi.Interval{
		Condition: monitorapi.Condition{
			Locator: monitorapi.Locator{Keys: map[monitorapi.LocatorKey]string{
				monitorapi.LocatorAlertKey:     "TargetDown",
				monitorapi.LocatorNamespaceKey: "openshift-apiserver",
			}},
		},
		Source: monitorapi.SourceAlert,
		From:   eventTime.Add(-time.Minute),
		To:     eventTime.Add(time.Minute),
	}
	kubeAPIProgressing := monitorapi.Interval{
		Condition: monitorapi.Condition{
			Locator: monitorapi.Locator{Keys: map[monitorapi.LocatorKey]string{
				monitorapi.LocatorClusterOperatorKey: "kube-apiserver",
			}},
			Message: monitorapi.Message{
				Reason: monitorapi.NodeInstallerReason,
				Annotations: map[monitorapi.AnnotationKey]string{
					monitorapi.AnnotationCondition: "Progressing",
				},
			},
		},
		Source: monitorapi.SourceOperatorState,
		From:   eventTime.Add(-time.Minute),
		To:     eventTime.Add(time.Minute),
	}

	buildEvent := func(namespace, pod, reason, message string, count int) monitorapi.Interval {
		event := BuildTestDupeKubeEvent(namespace, pod, reason, message, count)
		event.From = eventTime
		event.To = eventTime
		return event
	}

	tests := []struct {
		name              string
		interval          monitorapi.Interval
		expectedAllowName string
	}{
		{
			name:     "rejects console probe above bound during TargetDown",
			interval: buildEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "ProbeError", consoleReadinessProbeError, singleNodeUpgradeProbeRepeatThreshold+1),
		},
		{
			name:     "rejects machine API probe error above bound while kube API progresses",
			interval: buildEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeError, singleNodeUpgradeProbeRepeatThreshold+1),
		},
		{
			name:     "rejects machine API probe failure above bound while kube API progresses",
			interval: buildEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "Unhealthy", machineAPIStartupProbeFailed, singleNodeUpgradeProbeRepeatThreshold+1),
		},
		{
			name:     "rejects console probe in another namespace during TargetDown",
			interval: buildEvent("openshift-console", "console-operator-75598d57fd-dq888", "ProbeError", consoleReadinessProbeError, singleNodeUpgradeProbeRepeatThreshold),
		},
		{
			name:     "rejects console probe for another pod during TargetDown",
			interval: buildEvent("openshift-console-operator", "console-operator", "ProbeError", consoleReadinessProbeError, singleNodeUpgradeProbeRepeatThreshold),
		},
		{
			name:     "rejects console probe with another reason during TargetDown",
			interval: buildEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "Unhealthy", consoleReadinessProbeError, singleNodeUpgradeProbeRepeatThreshold),
		},
		{
			name:     "rejects console probe with another message during TargetDown",
			interval: buildEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "ProbeError", "Readiness probe error: Get \"https://10.128.0.18:9443/healthz\": dial tcp 10.128.0.18:9443: connect: connection refused", singleNodeUpgradeProbeRepeatThreshold),
		},
		{
			name:     "rejects machine API probe in another namespace while kube API progresses",
			interval: buildEvent("openshift-machine-config-operator", "machine-api-controllers-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeError, singleNodeUpgradeProbeRepeatThreshold),
		},
		{
			name:     "rejects machine API probe for another pod while kube API progresses",
			interval: buildEvent("openshift-machine-api", "machine-api-operator-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeError, singleNodeUpgradeProbeRepeatThreshold),
		},
		{
			name:     "rejects machine API probe with another reason while kube API progresses",
			interval: buildEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "Unhealthy", machineAPIStartupProbeError, singleNodeUpgradeProbeRepeatThreshold),
		},
		{
			name:     "rejects machine API probe with another message while kube API progresses",
			interval: buildEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "ProbeError", "Startup probe error: Get \"http://10.128.0.56:9441/healthz\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)", singleNodeUpgradeProbeRepeatThreshold),
		},
		{
			name:              "allows bounded console probe during TargetDown",
			interval:          buildEvent("openshift-console-operator", "console-operator-75598d57fd-dq888", "ProbeError", consoleReadinessProbeError, singleNodeUpgradeProbeRepeatThreshold),
			expectedAllowName: "SingleNodeConsoleOperatorReadinessProbeError",
		},
		{
			name:              "allows bounded machine API probe error while kube API progresses",
			interval:          buildEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "ProbeError", machineAPIStartupProbeError, singleNodeUpgradeProbeRepeatThreshold),
			expectedAllowName: "SingleNodeMachineAPIStartupProbeError",
		},
		{
			name:              "allows bounded machine API probe failure while kube API progresses",
			interval:          buildEvent("openshift-machine-api", "machine-api-controllers-869c4d6f45-p74jx", "Unhealthy", machineAPIStartupProbeFailed, singleNodeUpgradeProbeRepeatThreshold),
			expectedAllowName: "SingleNodeMachineAPIStartupProbeFailed",
		},
		{
			name:              "preserves other connection refused allowances during TargetDown",
			interval:          buildEvent("openshift-other", "other-operator", "ProbeError", "Readiness probe error: Get \"https://10.128.0.19:9443/readyz\": dial tcp 10.128.0.19:9443: connect: connection refused", singleNodeUpgradeProbeRepeatThreshold+1),
			expectedAllowName: "ConnectionErrorDuringSingleNodeAPIServerTargetDown",
		},
		{
			name:              "preserves other timeout allowances while kube API progresses",
			interval:          buildEvent("openshift-other", "other-operator", "Unhealthy", machineAPIStartupProbeFailed, singleNodeUpgradeProbeRepeatThreshold+1),
			expectedAllowName: "KubeAPIServerProgressingDuringSingleNodeUpgrade",
		},
		{
			name:     "rejects compatibility-requirements operator probe above bound during TargetDown",
			interval: buildEvent(compatibilityRequirementsNamespace, compatibilityRequirementsOperatorPod, "ProbeError", compatibilityRequirementsReadinessProbeError, singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold+1),
		},
		{
			name:     "rejects compatibility-requirements controllers probe above bound during TargetDown",
			interval: buildEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", compatibilityRequirementsReadinessProbeError, singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold+1),
		},
		{
			name:     "rejects compatibility-requirements probe for an unmanaged pod name during TargetDown",
			interval: buildEvent(compatibilityRequirementsNamespace, "compatibility-requirements-operator", "ProbeError", compatibilityRequirementsReadinessProbeError, singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold),
		},
		{
			name:     "rejects compatibility-requirements probe on another port during TargetDown",
			interval: buildEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", "Readiness probe error: Get \"http://10.128.0.99:8443/readyz\": dial tcp 10.128.0.99:8443: connect: connection refused\nbody: \n", singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold),
		},
		{
			name:     "rejects compatibility-requirements probe with mismatched dial address during TargetDown",
			interval: buildEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", "Readiness probe error: Get \"http://10.128.0.99:9440/readyz\": dial tcp 10.128.0.50:9440: connect: connection refused\nbody: \n", singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold),
		},
		{
			name:              "allows bounded compatibility-requirements operator probe during TargetDown",
			interval:          buildEvent(compatibilityRequirementsNamespace, compatibilityRequirementsOperatorPod, "ProbeError", compatibilityRequirementsReadinessProbeError, singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold),
			expectedAllowName: "SingleNodeCompatibilityRequirementsOperatorReadinessProbeError",
		},
		{
			name:              "allows bounded compatibility-requirements controllers probe during TargetDown",
			interval:          buildEvent(compatibilityRequirementsNamespace, compatibilityRequirementsControllersPod, "ProbeError", compatibilityRequirementsReadinessProbeError, singleNodeUpgradeCompatibilityRequirementsProbeRepeatThreshold),
			expectedAllowName: "SingleNodeCompatibilityRequirementsControllersReadinessProbeError",
		},
		{
			name:     "rejects EBS CSI driver not registered FailedMount above bound during overlap windows",
			interval: buildEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 41),
		},
		{
			name: "keeps no CNI pod sandbox event rejected during overlap windows",
			interval: buildEvent("openshift-insights", "periodic-gathering-7rrt5-bx7ts", "FailedCreatePodSandBox",
				"Failed to create pod sandbox: rpc error: code = Unknown desc = failed to create pod network sandbox: no CNI configuration file in /etc/kubernetes/cni/net.d/. Has your network provider started?",
				DuplicateEventThreshold+1),
		},
	}

	registry := NewUpgradePathologicalEventMatchers(nil, monitorapi.Intervals{targetDown, kubeAPIProgressing})
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			allowed, matcher := registry.AllowedByAny(test.interval, v1.SingleReplicaTopologyMode)
			if test.expectedAllowName == "" {
				require.False(t, allowed)
				require.Nil(t, matcher)
				return
			}
			require.True(t, allowed)
			require.NotNil(t, matcher)
			assert.Equal(t, test.expectedAllowName, matcher.Name())
		})
	}
}

// TestCompatibilityRequirementsProbeNotAllowedByStableRegistry confirms the compatibility-requirements
// readiness ProbeError allowances exist only in the upgrade registry. On a normal (stable) system the
// evaluator must not tolerate these repeats, even on SingleReplica, so a genuine steady-state blow-up is
// still caught.
func TestCompatibilityRequirementsProbeNotAllowedByStableRegistry(t *testing.T) {
	const (
		namespace                     = "openshift-compatibility-requirements-operator"
		operatorPod                   = "compatibility-requirements-operator-86dbfd6999-kgvvq"
		controllersPod                = "compatibility-requirements-controllers-7b6cbb6f9-xhbk5"
		readinessProbeConnectionError = "Readiness probe error: Get \"http://10.128.0.99:9440/readyz\": dial tcp 10.128.0.99:9440: connect: connection refused\nbody: \n"
	)

	stableRegistry := NewUniversalPathologicalEventMatchers(nil, nil)

	for _, name := range []string{
		"SingleNodeCompatibilityRequirementsOperatorReadinessProbeError",
		"SingleNodeCompatibilityRequirementsControllersReadinessProbeError",
	} {
		if _, err := stableRegistry.GetMatcherByName(name); err == nil {
			t.Errorf("matcher %q must not be registered in the stable registry", name)
		}
	}

	for _, pod := range []string{operatorPod, controllersPod} {
		interval := BuildTestDupeKubeEvent(namespace, pod, "ProbeError", readinessProbeConnectionError, 30)
		allowed, matcher := stableRegistry.AllowedByAny(interval, v1.SingleReplicaTopologyMode)
		require.False(t, allowed, "stable registry must not allow compatibility-requirements probe for pod %s", pod)
		require.Nil(t, matcher)
	}
}

// TestEBSCSIDriverNotRegisteredFailedMountOnlyInUpgradeRegistry confirms the EBS CSI FailedMount
// allowance is registered for upgrades only, so the stable registry still rejects these repeats.
func TestEBSCSIDriverNotRegisteredFailedMountOnlyInUpgradeRegistry(t *testing.T) {
	_, err := NewUpgradePathologicalEventMatchers(nil, nil).GetMatcherByName(ebsCSIDriverNotRegisteredFailedMountMatcher)
	require.NoError(t, err)

	stableRegistry := NewUniversalPathologicalEventMatchers(nil, nil)
	_, err = stableRegistry.GetMatcherByName(ebsCSIDriverNotRegisteredFailedMountMatcher)
	require.Error(t, err)

	allowed, matcher := stableRegistry.AllowedByAny(
		BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount", ebsCSIDriverNotRegisteredFailedMount, 25),
		v1.SingleReplicaTopologyMode)
	require.False(t, allowed)
	require.Nil(t, matcher)
}

// TestEBSCSIDriverNotRegisteredFailedMountRequiresExactMessage pins the anchored, escaped message
// regex: changing any literal dot, the framing, or the volume name shape must not be allowed.
func TestEBSCSIDriverNotRegisteredFailedMountRequiresExactMessage(t *testing.T) {
	const message = ebsCSIDriverNotRegisteredFailedMount
	nearMisses := map[string]string{
		"aggregated prefix":   "(combined from similar events): " + message,
		"trailing text":       message + " (will retry)",
		"non-PVC volume name": strings.Replace(message, "pvc-0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", "prometheus-data", 1),
	}
	for i := range message {
		if message[i] == '.' {
			nearMisses[fmt.Sprintf("dot at offset %d replaced", i)] = message[:i] + "-" + message[i+1:]
		}
	}
	require.Len(t, nearMisses, 9, "fixture should have six literal dots")

	registry := NewUpgradePathologicalEventMatchers(nil, nil)
	for name, nearMiss := range nearMisses {
		t.Run(name, func(t *testing.T) {
			allowed, matcher := registry.AllowedByAny(
				BuildTestDupeKubeEvent("openshift-monitoring", "prometheus-k8s-0", "FailedMount", nearMiss, 25),
				v1.SingleReplicaTopologyMode)
			require.False(t, allowed)
			require.Nil(t, matcher)
		})
	}
}

// TestSingleNodeUpgradeEBSCSIDriverNotRegisteredFailedMountEvaluation runs the EBS CSI FailedMount
// allowance through testDuplicatedEvents, the evaluator path of the pathological events monitor test.
func TestSingleNodeUpgradeEBSCSIDriverNotRegisteredFailedMountEvaluation(t *testing.T) {
	const testName = "events should not repeat pathologically"

	tests := []struct {
		name     string
		upgrade  bool
		topology v1.TopologyMode
		pod      string
		count    int
		wantPass bool
	}{
		{name: "passes upgrade on single replica at 25 repeats", upgrade: true, topology: v1.SingleReplicaTopologyMode, pod: "prometheus-k8s-0", count: 25, wantPass: true},
		{name: "passes upgrade on single replica at bound 40", upgrade: true, topology: v1.SingleReplicaTopologyMode, pod: "prometheus-k8s-1", count: 40, wantPass: true},
		{name: "fails upgrade on single replica above bound 40", upgrade: true, topology: v1.SingleReplicaTopologyMode, pod: "prometheus-k8s-0", count: 41},
		{name: "fails upgrade on highly available topology", upgrade: true, topology: v1.HighlyAvailableTopologyMode, pod: "prometheus-k8s-0", count: 25},
		{name: "fails upgrade with unknown topology", upgrade: true, pod: "prometheus-k8s-0", count: 25},
		{name: "fails non-upgrade run on single replica", topology: v1.SingleReplicaTopologyMode, pod: "prometheus-k8s-0", count: 25},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			events := monitorapi.Intervals{
				BuildTestDupeKubeEvent("openshift-monitoring", test.pod, "FailedMount", ebsCSIDriverNotRegisteredFailedMount, test.count),
			}
			registry := NewUniversalPathologicalEventMatchers(nil, events)
			if test.upgrade {
				registry = NewUpgradePathologicalEventMatchers(nil, events)
			}
			evaluator := duplicateEventsEvaluator{registry: registry, topology: test.topology}

			found := false
			for _, junit := range evaluator.testDuplicatedEvents(testName, false, events, nil, false) {
				if junit.Name != getJUnitName(testName, "openshift-monitoring") {
					continue
				}
				found = true
				if test.wantPass {
					assert.Nil(t, junit.FailureOutput)
					continue
				}
				require.NotNil(t, junit.FailureOutput)
				assert.Contains(t, junit.FailureOutput.Output, fmt.Sprintf("event happened %d times", test.count))
				assert.Contains(t, junit.FailureOutput.Output, "result=reject")
			}
			require.True(t, found, "expected a junit for ns/openshift-monitoring")
		})
	}
}

func TestPathologicalEventsWithNamespaces(t *testing.T) {
	from := time.Unix(872827200, 0).In(time.UTC)
	to := time.Unix(872827200, 0).In(time.UTC)

	tests := []struct {
		name            string
		namespace       string
		platform        v1.PlatformType
		topology        v1.TopologyMode
		intervals       []monitorapi.Interval
		expectedMessage string
	}{
		{
			name: "matches 22 with namespace openshift",
			intervals: []monitorapi.Interval{
				monitorapi.NewInterval(monitorapi.SourceKubeEvent, monitorapi.Info).
					Locator(monitorapi.Locator{Keys: map[monitorapi.LocatorKey]string{
						monitorapi.LocatorNamespaceKey: "openshift",
					}}).Message(
					monitorapi.NewMessage().Reason("SomeEvent1").HumanMessage("foo").
						WithAnnotation(monitorapi.AnnotationCount, "22")).
					Build(time.Unix(872827200, 0).In(time.UTC), time.Unix(872827200, 0).In(time.UTC)),
			},
			namespace:       "openshift",
			platform:        v1.AWSPlatformType,
			topology:        v1.SingleReplicaTopologyMode,
			expectedMessage: "1 events happened too frequently\n\nevent happened 22 times, something is wrong: namespace/openshift - reason/SomeEvent1 foo (04:00:00Z) result=reject ",
		},
		{
			name: "matches 22 with namespace e2e",
			intervals: []monitorapi.Interval{
				monitorapi.NewInterval(monitorapi.SourceKubeEvent, monitorapi.Info).
					Locator(monitorapi.Locator{Keys: map[monitorapi.LocatorKey]string{
						monitorapi.LocatorNamespaceKey: "random",
					}}).Message(
					monitorapi.NewMessage().Reason("SomeEvent1").HumanMessage("foo").
						WithAnnotation(monitorapi.AnnotationCount, "22")).
					Build(time.Unix(872827200, 0).In(time.UTC), time.Unix(872827200, 0).In(time.UTC)),
			},
			namespace:       "",
			platform:        v1.AWSPlatformType,
			topology:        v1.SingleReplicaTopologyMode,
			expectedMessage: "1 events happened too frequently\n\nevent happened 22 times, something is wrong: namespace/random - reason/SomeEvent1 foo (04:00:00Z) result=reject ",
		},
		{
			name: "matches 22 with no namespace",
			intervals: []monitorapi.Interval{
				monitorapi.NewInterval(monitorapi.SourceKubeEvent, monitorapi.Info).
					Locator(monitorapi.Locator{Keys: map[monitorapi.LocatorKey]string{}}).Message(
					monitorapi.NewMessage().Reason("SomeEvent1").HumanMessage("foo").
						WithAnnotation(monitorapi.AnnotationCount, "22")).
					Build(time.Unix(872827200, 0).In(time.UTC), time.Unix(872827200, 0).In(time.UTC)),
			},
			namespace:       "",
			platform:        v1.AWSPlatformType,
			topology:        v1.SingleReplicaTopologyMode,
			expectedMessage: "1 events happened too frequently\n\nevent happened 22 times, something is wrong:  - reason/SomeEvent1 foo (04:00:00Z) result=reject ",
		},
		{
			name: "matches 12 with namespace openshift",
			intervals: []monitorapi.Interval{
				monitorapi.NewInterval(monitorapi.SourceKubeEvent, monitorapi.Info).
					Locator(monitorapi.Locator{Keys: map[monitorapi.LocatorKey]string{
						monitorapi.LocatorNamespaceKey: "openshift",
					}}).Message(
					monitorapi.NewMessage().Reason("SomeEvent1").HumanMessage("foo").
						WithAnnotation(monitorapi.AnnotationCount, "12")).
					Build(time.Unix(872827200, 0).In(time.UTC), time.Unix(872827200, 0).In(time.UTC)),
			},
			namespace:       "openshift",
			platform:        v1.AWSPlatformType,
			topology:        v1.SingleReplicaTopologyMode,
			expectedMessage: "",
		},
		{
			// This is ignored because it was during a master NodeUpdate interval
			name: "ignore FailedScheduling in openshift-controller-manager if masters are updating",
			intervals: []monitorapi.Interval{
				{
					Condition: monitorapi.Condition{
						Level: monitorapi.Info,
						Locator: monitorapi.Locator{
							Type: monitorapi.LocatorTypeNode,
							Keys: map[monitorapi.LocatorKey]string{}, // what node doesn't matter, all we can do is see if masters are updating
						},
						Message: monitorapi.Message{
							Reason:       monitorapi.NodeUpdateReason,
							HumanMessage: "config/rendered-master-5ab4844b3b5a58958785e2c27d99f50f phase/Update roles/control-plane,master reached desired config roles/control-plane,master",
							Annotations: map[monitorapi.AnnotationKey]string{
								monitorapi.AnnotationConstructed: "node-lifecycle-constructor",
								monitorapi.AnnotationPhase:       "Update",
								monitorapi.AnnotationRoles:       "control-plane,master",
							},
						},
					},
					Source: monitorapi.SourceNodeState,
					From:   from.Add(-1 * time.Minute),
					To:     to.Add(1 * time.Minute),
				},

				monitorapi.NewInterval(monitorapi.SourceKubeEvent, monitorapi.Info).
					Locator(monitorapi.Locator{Keys: map[monitorapi.LocatorKey]string{
						monitorapi.LocatorNamespaceKey: "openshift-controller-manager",
					}}).Message(
					monitorapi.NewMessage().Reason("FailedScheduling").
						HumanMessage("0/6 nodes are available: 2 node(s) were unschedulable, 4 node(s) didn't match pod anti-affinity rules. preemption: 0/6 nodes are available: 2 Preemption is not helpful for scheduling, 4 No preemption victims found for incoming pod..").
						WithAnnotation(monitorapi.AnnotationCount, "22")).
					Build(time.Unix(872827200, 0).In(time.UTC), time.Unix(872827200, 0).In(time.UTC)),
			},
			namespace:       "openshift-controller-manager",
			platform:        v1.AWSPlatformType,
			topology:        v1.HighlyAvailableTopologyMode,
			expectedMessage: "",
		},
		{
			// This is not ignored because there were no masters in NodeUpdate
			name: "match FailedScheduling in openshift-controller-manager when masters are not updating",
			intervals: []monitorapi.Interval{
				monitorapi.NewInterval(monitorapi.SourceKubeEvent, monitorapi.Info).
					Locator(monitorapi.Locator{Keys: map[monitorapi.LocatorKey]string{
						monitorapi.LocatorNamespaceKey: "openshift-controller-manager",
					}}).Message(
					monitorapi.NewMessage().Reason("FailedScheduling").
						HumanMessage("0/6 nodes are available: 2 node(s) were unschedulable, 4 node(s) didn't match pod anti-affinity rules. preemption: 0/6 nodes are available: 2 Preemption is not helpful for scheduling, 4 No preemption victims found for incoming pod..").
						WithAnnotation(monitorapi.AnnotationCount, "22")).
					Build(time.Unix(872827200, 0).In(time.UTC), time.Unix(872827200, 0).In(time.UTC)),
			},
			namespace:       "openshift-controller-manager",
			platform:        v1.AWSPlatformType,
			topology:        v1.HighlyAvailableTopologyMode,
			expectedMessage: "1 events happened too frequently\n\nevent happened 22 times, something is wrong: namespace/openshift-controller-manager - reason/FailedScheduling 0/6 nodes are available: 2 node(s) were unschedulable, 4 node(s) didn't match pod anti-affinity rules. preemption: 0/6 nodes are available: 2 Preemption is not helpful for scheduling, 4 No preemption victims found for incoming pod.. (04:00:00Z) result=reject ",
		},
		{
			// This still matches despite the masters updating because it's not in an openshift namespace
			name: "match FailedScheduling outside openshift namespaces if masters are updating",
			intervals: []monitorapi.Interval{
				{
					Condition: monitorapi.Condition{
						Level: monitorapi.Info,
						Locator: monitorapi.Locator{
							Type: monitorapi.LocatorTypeNode,
							Keys: map[monitorapi.LocatorKey]string{}, // what node doesn't matter, all we can do is see if masters are updating
						},
						Message: monitorapi.Message{
							Reason:       monitorapi.NodeUpdateReason,
							HumanMessage: "config/rendered-master-5ab4844b3b5a58958785e2c27d99f50f phase/Update roles/control-plane,master reached desired config roles/control-plane,master",
							Annotations: map[monitorapi.AnnotationKey]string{
								monitorapi.AnnotationConstructed: "node-lifecycle-constructor",
								monitorapi.AnnotationPhase:       "Update",
								monitorapi.AnnotationRoles:       "control-plane,master",
							},
						},
					},
					Source: monitorapi.SourceNodeState,
					From:   from.Add(-1 * time.Minute),
					To:     to.Add(1 * time.Minute),
				},
				monitorapi.NewInterval(monitorapi.SourceKubeEvent, monitorapi.Info).
					Locator(monitorapi.Locator{Keys: map[monitorapi.LocatorKey]string{
						monitorapi.LocatorNamespaceKey: "mynamespace",
					}}).Message(
					monitorapi.NewMessage().Reason("FailedScheduling").
						HumanMessage("0/6 nodes are available: 2 node(s) were unschedulable, 4 node(s) didn't match pod anti-affinity rules. preemption: 0/6 nodes are available: 2 Preemption is not helpful for scheduling, 4 No preemption victims found for incoming pod..").
						WithAnnotation(monitorapi.AnnotationCount, "22")).
					Build(time.Unix(872827200, 0).In(time.UTC), time.Unix(872827200, 0).In(time.UTC)),
			},
			namespace:       "mynamespace",
			platform:        v1.AWSPlatformType,
			topology:        v1.HighlyAvailableTopologyMode,
			expectedMessage: "1 events happened too frequently\n\nevent happened 22 times, something is wrong:  - ns/mynamespace reason/FailedScheduling 0/6 nodes are available: 2 node(s) were unschedulable, 4 node(s) didn't match pod anti-affinity rules. preemption: 0/6 nodes are available: 2 Preemption is not helpful for scheduling, 4 No preemption victims found for incoming pod.. (04:00:00Z) result=reject ",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {

			events := monitorapi.Intervals(test.intervals)

			// Using upgrade for now, this has everything:
			registry := NewUpgradePathologicalEventMatchers(nil, test.intervals)

			evaluator := duplicateEventsEvaluator{
				registry: registry,
				platform: test.platform,
				topology: test.topology,
			}

			testName := "events should not repeat"
			junits := evaluator.testDuplicatedEvents(testName, false, events, nil, false)
			namespaces := getNamespacesForJUnits()
			assert.Equal(t, len(namespaces), len(junits), "didn't get junits for all known namespaces")

			jUnitName := getJUnitName(testName, test.namespace)
			for _, junit := range junits {
				if (junit.Name == jUnitName) && (test.expectedMessage != "") {
					require.NotNil(t, junit.FailureOutput, "expected junit to have failure output")
					assert.Equal(t, test.expectedMessage, junit.FailureOutput.Output)
				} else {
					if !assert.Nil(t, junit.FailureOutput, "expected success but got failure output") {
						t.Log(junit.FailureOutput.Output)
					}
				}
			}

		})
	}
}

func TestMakeProbeTestEventsGroup(t *testing.T) {

	tests := []struct {
		name            string
		intervals       monitorapi.Intervals
		match           bool
		matcher         *SimplePathologicalEventMatcher
		operator        string
		expectedMessage string
	}{
		{
			name: "matches 22 before",
			intervals: monitorapi.Intervals{
				BuildTestDupeKubeEvent("openshift-oauth-apiserver", "", "ProbeError",
					"foo Liveness probe error: Get \"https://10.128.0.21:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred", 22),
				BuildTestDupeKubeEvent("openshift-oauth-apiserver", "", "ProbeError",
					"foo Liveness probe error: Get \"https://10.128.0.21:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred", 21),
			},
			match:           true,
			operator:        "openshift-oauth-apiserver",
			matcher:         ProbeErrorLiveness,
			expectedMessage: "I namespace/openshift-oauth-apiserver count/22 reason/ProbeError foo Liveness probe error: Get \"https://10.128.0.21:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred\n",
		},
		{
			name: "no matches 22 before",
			intervals: monitorapi.Intervals{
				BuildTestDupeKubeEvent("e2e", "", "ProbeError",
					"foo Liveness probe error: Get \"https://10.128.0.21:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred",
					22),
				BuildTestDupeKubeEvent("e2e", "", "ProbeError",
					"foo Liveness probe error: Get \"https://10.128.0.21:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred",
					21),
			},
			match:           false,
			operator:        "e2e",
			matcher:         ProbeErrorConnectionRefused,
			expectedMessage: "",
		},
		{
			name: "matches 25 after",
			intervals: monitorapi.Intervals{
				BuildTestDupeKubeEvent("openshift-oauth-apiserver", "apiserver-647fc6c7bf-s8b4h", "ProbeError",
					"Readiness probe error: Get \"https://10.128.0.38:8443/readyz\": dial tcp 10.128.0.38:8443: connect: connection refused occurred",
					22),
				BuildTestDupeKubeEvent("openshift-oauth-apiserver", "apiserver-647fc6c7bf-s8b4h", "ProbeError",
					"Readiness probe error: Get \"https://10.128.0.38:8443/readyz\": dial tcp 10.128.0.38:8443: connect: connection refused occurred",
					25),
			},
			operator:        "openshift-oauth-apiserver",
			match:           true,
			matcher:         ProbeErrorConnectionRefused,
			expectedMessage: "I namespace/openshift-oauth-apiserver pod/apiserver-647fc6c7bf-s8b4h count/25 reason/ProbeError Readiness probe error: Get \"https://10.128.0.38:8443/readyz\": dial tcp 10.128.0.38:8443: connect: connection refused occurred\n",
		},
		{
			name: "no matches 25 after",
			intervals: monitorapi.Intervals{
				BuildTestDupeKubeEvent("openshift-oauth-apiserver", "apiserver-647fc6c7bf-s8b4h", "ProbeError",
					"Readiness probe error: Get \"https://10.128.0.38:8443/readyz\": dial tcp 10.128.0.38:8443: connect: connection refused occurred",
					22),
				BuildTestDupeKubeEvent("openshift-oauth-apiserver", "apiserver-647fc6c7bf-s8b4h", "ProbeError",
					"Readiness probe error: Get \"https://10.128.0.38:8443/readyz\": dial tcp 10.128.0.38:8443: connect: connection refused occurred",
					25),
			},
			operator:        "openshift-oauth-apiserver",
			match:           false,
			matcher:         ProbeErrorLiveness,
			expectedMessage: "",
		},
		{
			name: "matches 22 below with below threshold following",
			intervals: monitorapi.Intervals{
				BuildTestDupeKubeEvent("openshift-oauth-apiserver", "", "ProbeError",
					"Readiness probe error: Get \"https://10.130.0.15:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred ",
					22),
				BuildTestDupeKubeEvent("openshift-oauth-apiserver", "", "ProbeError",
					"Readiness probe error: Get \"https://10.130.0.15:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred ",
					5),
			},
			operator:        "openshift-oauth-apiserver",
			match:           true,
			matcher:         ProbeErrorTimeoutAwaitingHeaders,
			expectedMessage: "I namespace/openshift-oauth-apiserver count/22 reason/ProbeError Readiness probe error: Get \"https://10.130.0.15:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred\n",
		},
		{
			name: "no matches 22 below with below threshold following",
			intervals: monitorapi.Intervals{
				BuildTestDupeKubeEvent("", "", "ProbeError",
					"Readiness probe error: Get \"https://10.130.0.15:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred",
					22),
				BuildTestDupeKubeEvent("", "", "ProbeError",
					"Readiness probe error: Get \"https://10.130.0.15:8443/healthz\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers) occurred",
					5),
			},
			operator:        "openshift-oauth-apiserver",
			match:           false,
			matcher:         ProbeErrorConnectionRefused,
			expectedMessage: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {

			events := test.intervals

			junits := MakeProbeTest("Test Test", events, test.operator, test.matcher, DuplicateEventThreshold)

			assert.GreaterOrEqual(t, len(junits), 1, "Didn't get junit for duplicated event")

			if test.match {
				require.NotNil(t, junits[0].FailureOutput)
				assert.Contains(t, junits[0].FailureOutput.Output, test.expectedMessage)
			} else {
				assert.Nil(t, junits[0].FailureOutput, "expected case to not match, but it did: %s", test.name)
			}

		})
	}
}

func TestPathologicalEventsTopologyAwareHintsDisabled(t *testing.T) {
	from := time.Unix(872827200, 0).In(time.UTC)
	to := time.Unix(872827200, 0).In(time.UTC)

	tests := []struct {
		name            string
		namespace       string
		intervals       []monitorapi.Interval
		expectedMessage string
	}{
		{
			// This is ignored because the node is tainted by test
			name: "ignore TopologyAwareHintsDisabled before dns container ready",
			intervals: []monitorapi.Interval{
				{
					Condition: monitorapi.Condition{
						Level: monitorapi.Info,
						Locator: monitorapi.Locator{
							Type: monitorapi.LocatorTypeE2ETest,
							Keys: map[monitorapi.LocatorKey]string{
								monitorapi.LocatorE2ETestKey: "[sig-node] NoExecuteTaintManager Single Pod [Serial] doesn't evict pod with tolerations from tainted nodes [Skipped:SingleReplicaTopology] [Suite:openshift/conformance/serial] [Suite:k8s]",
							},
						},
						Message: monitorapi.Message{},
					},
					Source: monitorapi.SourceE2ETest,
					From:   from.Add(-10 * time.Minute),
					To:     to.Add(10 * time.Minute),
				},
				{
					Condition: monitorapi.Condition{
						Level: monitorapi.Info,
						Locator: monitorapi.Locator{
							Type: monitorapi.LocatorTypePod,
							Keys: map[monitorapi.LocatorKey]string{
								monitorapi.LocatorNamespaceKey: "openshift-dns",
								monitorapi.LocatorPodKey:       "dns-default-jq2qn",
							},
						},
						Message: monitorapi.Message{
							Reason: monitorapi.PodReasonGracefulDeleteStarted,
							Annotations: map[monitorapi.AnnotationKey]string{
								monitorapi.AnnotationConstructed: "pod-lifecycle-constructor",
								monitorapi.AnnotationReason:      "GracefulDelete",
							},
						},
					},
					Source: monitorapi.SourcePodState,
					From:   from.Add(-5 * time.Minute),
					To:     to.Add(1 * time.Minute),
				},
				{
					Condition: monitorapi.Condition{
						Level: monitorapi.Info,
						Locator: monitorapi.Locator{
							Type: "",
							Keys: map[monitorapi.LocatorKey]string{
								monitorapi.LocatorNamespaceKey:   "openshift-dns",
								monitorapi.LocatorKey("service"): "dns-default",
								monitorapi.LocatorHmsgKey:        "ade328ddf3",
							},
						},
						Message: monitorapi.Message{
							Reason:       "TopologyAwareHintsDisabled",
							HumanMessage: "Unable to allocate minimum required endpoints to each zone without exceeding overload threshold (5 endpoints, 3 zones), addressType: IPv4",
							Annotations: map[monitorapi.AnnotationKey]string{
								monitorapi.AnnotationReason:       "TopologyAwareHintsDisabled",
								monitorapi.AnnotationPathological: "true",
								monitorapi.AnnotationCount:        "23",
							},
						},
					},
					From: from.Add(11 * time.Minute),
					To:   to.Add(12 * time.Minute),
				},
				{
					Condition: monitorapi.Condition{
						Level: monitorapi.Info,
						Locator: monitorapi.Locator{
							Type: monitorapi.LocatorTypeContainer,
							Keys: map[monitorapi.LocatorKey]string{
								monitorapi.LocatorNamespaceKey: "openshift-dns",
								monitorapi.LocatorContainerKey: "dns",
								monitorapi.LocatorPodKey:       "dns-default-jq2qn",
							},
						},
						Message: monitorapi.Message{
							Reason: monitorapi.ContainerReasonReady,
							Annotations: map[monitorapi.AnnotationKey]string{
								monitorapi.AnnotationConstructed: "pod-lifecycle-constructor",
								monitorapi.AnnotationReason:      "Ready",
							},
						},
					},
					Source: monitorapi.SourcePodState,
					From:   from.Add(15 * time.Minute),
					To:     to.Add(16 * time.Minute),
				},
			},
			namespace:       "openshift-dns",
			expectedMessage: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {

			events := monitorapi.Intervals(test.intervals)
			evaluator := duplicateEventsEvaluator{
				registry: NewUniversalPathologicalEventMatchers(nil, events),
			}

			testName := "events should not repeat"
			junits := evaluator.testDuplicatedEvents(testName, false, events, nil, false)
			jUnitName := getJUnitName(testName, test.namespace)
			for _, junit := range junits {
				t.Logf("checking junit: %s", junit.Name)
				if (junit.Name == jUnitName) && (test.expectedMessage != "") {
					require.NotNil(t, junit.FailureOutput)
					assert.Equal(t, test.expectedMessage, junit.FailureOutput.Output)
				} else {
					if !assert.Nil(t, junit.FailureOutput, "expected success but got failure output for junit: %s", junit.Name) {
						t.Log(junit.FailureOutput.Output)
					}
				}
			}

		})
	}
}

func TestPathologicalEventsPrometheusReadinessProbeErrors(t *testing.T) {
	const namespace = "openshift-monitoring"

	unhealthyReasonPathologicalMessageWithHumanMessage := func(humanMessage string, repetitionCount int) monitorapi.Message {
		return monitorapi.Message{
			Reason:       monitorapi.UnhealthyReason,
			HumanMessage: humanMessage,
			Annotations: map[monitorapi.AnnotationKey]string{
				monitorapi.AnnotationCount:        fmt.Sprintf("%d", repetitionCount),
				monitorapi.AnnotationPathological: "true",
			},
		}
	}

	nsLocatorWithPodKey := func(pod, ns string) monitorapi.Locator {
		return monitorapi.Locator{
			Type: monitorapi.LocatorTypePod,
			Keys: map[monitorapi.LocatorKey]string{
				monitorapi.LocatorNamespaceKey: ns,
				monitorapi.LocatorPodKey:       pod,
			},
		}
	}

	tests := []struct {
		name            string
		expectedMessage string
		pod             string
		ns              string
		humanMessage    string
		repetitionCount int
	}{
		{
			name:            "Readiness probe error (stopping container) on first Prometheus pod",
			expectedMessage: "",
			pod:             "prometheus-k8s-0",
			ns:              namespace,
			humanMessage:    "Readiness probe errored: rpc error: code = Unknown desc = command error: cannot register an exec PID: container is stopping, stdout: , stderr: , exit code -1",
			repetitionCount: 100,
		},
		{
			name:            "Readiness probe error (terminated container) on second Prometheus pod",
			expectedMessage: "",
			pod:             "prometheus-k8s-1",
			ns:              namespace,
			humanMessage:    "Readiness probe errored: rpc error: code = NotFound desc = container is not created or running: checking if PID of 58577e7deb7b8ae87b8029b9988fa268613748d0743ce989748f27e52b199ef5 is running failed: container process not found",
			repetitionCount: 100,
		},
		{
			name:            "Readiness probe error (stopping container, different human message) on second Prometheus pod",
			expectedMessage: "",
			pod:             "prometheus-k8s-1",
			ns:              namespace,
			humanMessage:    "Readiness probe errored and resulted in unknown state: rpc error: code = Unknown desc = command error: cannot register an exec PID: container is stopping, stdout: , stderr: , exit code -1",
			repetitionCount: 100,
		},
		{
			name:            "Readiness probe error (stopping container) on a Prometheus pod in a different namespace should not be ignored",
			expectedMessage: "1 events happened too frequently\n\nevent happened 100 times, something is wrong: namespace/foo pod/prometheus-k8s-1 - reason/Unhealthy Readiness probe errored and resulted in unknown state: rpc error: code = Unknown desc = command error: cannot register an exec PID: container is stopping, stdout: , stderr: , exit code -1 (00:00:00Z) result=reject ",
			pod:             "prometheus-k8s-1",
			ns:              "foo",
			humanMessage:    "Readiness probe errored and resulted in unknown state: rpc error: code = Unknown desc = command error: cannot register an exec PID: container is stopping, stdout: , stderr: , exit code -1",
			repetitionCount: 100,
		},
		{
			name:            "Readiness probe error (stopping container) on non-existent Prometheus pod should not be ignored",
			expectedMessage: "1 events happened too frequently\n\nevent happened 100 times, something is wrong: namespace/openshift-monitoring pod/prometheus-k8s-2 - reason/Unhealthy Readiness probe errored and resulted in unknown state: rpc error: code = Unknown desc = command error: cannot register an exec PID: container is stopping, stdout: , stderr: , exit code -1 (00:00:00Z) result=reject ",
			pod:             "prometheus-k8s-2",
			ns:              namespace,
			humanMessage:    "Readiness probe errored and resulted in unknown state: rpc error: code = Unknown desc = command error: cannot register an exec PID: container is stopping, stdout: , stderr: , exit code -1",
			repetitionCount: 100,
		},
		{
			name:            "Readiness probe error (stopping container, different human message) on a Prometheus pod should not be ignored above the acceptable limit",
			expectedMessage: "1 events happened too frequently\n\nevent happened 101 times, something is wrong: namespace/openshift-monitoring pod/prometheus-k8s-1 - reason/Unhealthy Readiness probe errored and resulted in unknown state: rpc error: code = Unknown desc = command error: cannot register an exec PID: container is stopping, stdout: , stderr: , exit code -1 (00:00:00Z) result=reject ",
			pod:             "prometheus-k8s-1",
			ns:              namespace,
			humanMessage:    "Readiness probe errored and resulted in unknown state: rpc error: code = Unknown desc = command error: cannot register an exec PID: container is stopping, stdout: , stderr: , exit code -1",
			repetitionCount: 101,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			events := monitorapi.Intervals([]monitorapi.Interval{
				{
					Condition: monitorapi.Condition{
						Locator: nsLocatorWithPodKey(test.pod, test.ns),
						Message: unhealthyReasonPathologicalMessageWithHumanMessage(test.humanMessage, test.repetitionCount),
					},
					Source: monitorapi.SourceKubeEvent,
				},
			})
			evaluator := duplicateEventsEvaluator{
				registry: NewUpgradePathologicalEventMatchers(nil, events),
			}

			testName := "events should not repeat"
			junits := evaluator.testDuplicatedEvents(testName, false, events, nil, false)
			jUnitName := getJUnitName(testName, test.ns)
			for _, junit := range junits {
				if junit.Name == jUnitName {
					if test.expectedMessage != "" {
						require.NotNil(t, junit.FailureOutput, "expected junit to have failure output")
						require.Equal(t, test.expectedMessage, junit.FailureOutput.Output)
					} else {
						require.Nil(t, junit.FailureOutput, "expected success but got failure output for junit: %s", junit.Name)
					}

					break
				}
			}
		})
	}
}
