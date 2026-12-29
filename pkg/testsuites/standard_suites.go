package testsuites

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/sirupsen/logrus"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/openshift/origin/pkg/test/extensions"
	"github.com/openshift/origin/pkg/test/extensions/suitelabel"
	"github.com/openshift/origin/pkg/test/ginkgo"

	// these register framework.NewFrameworkExtensions responsible for
	// executing post-test actions, here debug and metrics gathering
	// see https://github.com/kubernetes/kubernetes/blob/v1.26.0/test/e2e/framework/framework.go#L175-L181
	// for more details
	_ "k8s.io/kubernetes/test/e2e/framework/debug/init"
	_ "k8s.io/kubernetes/test/e2e/framework/metrics/init"

	_ "github.com/openshift/origin/test/extended"
)

func InternalTestSuites() []*ginkgo.TestSuite {
	copied := make([]*ginkgo.TestSuite, 0, len(staticSuites))
	for i := range staticSuites {
		curr := staticSuites[i]
		copied = append(copied, &curr)
	}
	mergeParentQualifiers(copied)
	return copied
}

// AllTestSuites returns all test suites including internal suites and extension suites.
// It validates that no suite names are duplicated across internal and extension suites.
func AllTestSuites(ctx context.Context) ([]*ginkgo.TestSuite, error) {
	suites := InternalTestSuites()

	if len(os.Getenv("OPENSHIFT_SKIP_EXTERNAL_TESTS")) > 0 {
		logrus.Warning("Using built-in suites only due to OPENSHIFT_SKIP_EXTERNAL_TESTS being set")
		return suites, nil
	}

	// Create a map to track suite names and their sources for better error reporting
	suiteNameToSources := make(map[string][]string)
	for _, suite := range suites {
		suiteNameToSources[suite.Name] = []string{"internal"}
	}

	// Extract all test binaries from the release payload
	cleanup, binaries, _, err := extensions.ExtractAllTestBinaries(ctx, 10, nil, false)
	if err != nil {
		return nil, fmt.Errorf("failed to extract test binaries: %w", err)
	}
	defer cleanup()

	// Get info from all binaries
	extensionInfos, err := binaries.Info(ctx, 4)
	if err != nil {
		return nil, fmt.Errorf("failed to get extension info: %w", err)
	}

	for _, e := range extensionInfos {
		for _, s := range e.Suites {
			extensionSource := fmt.Sprintf("extension %s:%s:%s", e.Component.Product, e.Component.Kind, e.Component.Name)
			if e.Source.SourceImage != "" {
				extensionSource = fmt.Sprintf("extension %s:%s:%s (image: %s)", e.Component.Product, e.Component.Kind, e.Component.Name, e.Source.SourceImage)
			}

			// Check if suite name conflicts with any existing suite name (internal or extension)
			if existingSources, exists := suiteNameToSources[s.Name]; exists {
				allSources := append(existingSources, extensionSource)
				return nil, fmt.Errorf("suite %q is declared by multiple sources: %v - there can be only one canonical source of a suite",
					s.Name, allSources)
			}

			// Add the suite name and its source to our tracking map
			suiteNameToSources[s.Name] = []string{extensionSource}

			var timeout time.Duration
			if s.TestTimeout != nil {
				timeout = *s.TestTimeout
			}

			suites = append(suites, &ginkgo.TestSuite{
				Name:                       s.Name,
				Description:                s.Description,
				Kind:                       ginkgo.KindExternal,
				Count:                      s.Count,
				Extension:                  e,
				Parents:                    s.Parents,
				Parallelism:                s.Parallelism,
				Qualifiers:                 s.Qualifiers,
				TestTimeout:                timeout,
				ClusterStabilityDuringTest: ginkgo.ClusterStabilityDuringTest(s.ClusterStability),
			})
		}
	}

	// Merge qualifiers from child suites into their declared parents. The fixed-point
	// loop handles arbitrary depth (e.g. extension → parallel → conformance).
	mergeParentQualifiers(suites)

	return suites, nil
}

// staticSuites are all known test suites this binary should run
var staticSuites = []ginkgo.TestSuite{
	{
		Name: "openshift/conformance",
		Description: templates.LongDesc(`
		Tests that ensure an OpenShift cluster and components are working properly.
		`),
		Parallelism: 30,
	},
	{
		Name: "openshift/conformance/parallel",
		Description: templates.LongDesc(`
		Only the portion of the openshift/conformance test suite that run in parallel.
		`),
		Parents: []string{"openshift/conformance"},
		Qualifiers: []string{
			withExcludedTestsFilter("name.contains('[Suite:openshift/conformance/parallel')"),
		},
		Parallelism:          30,
		MaximumAllowedFlakes: 15,
	},
	{
		Name: "openshift/conformance/serial",
		Description: templates.LongDesc(`
		Only the portion of the openshift/conformance test suite that run serially.
		`),
		Parents: []string{"openshift/conformance"},
		Qualifiers: []string{
			// Standard early and late tests are included in the serial suite
			withExcludedTestsFilter(withStandardEarlyOrLateTests("name.contains('[Suite:openshift/conformance/serial')")),
		},
		TestTimeout: 40 * time.Minute,
		Parallelism: 1,
	},
	{
		Name: "openshift/network/edge-disruptive",
		Description: templates.LongDesc(`
		Disruptive DNS operator, router, and ingress operator extension tests.
		`),
		Qualifiers: []string{
			`source in ["openshift:payload:cluster-dns-operator", "openshift:payload:router", "openshift:payload:cluster-ingress-operator"] && name.contains("[Disruptive]") && !name.contains("[Disabled:") && !name.contains("[Flaky]")`,
		},
		Parallelism:                1,
		TestTimeout:                90 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/network/on-prem-disruptive",
		Description: templates.LongDesc(`
		Disruptive tests for OpenShift-managed on-prem load balancers.
		`),
		Qualifiers: []string{
			`source == "openshift:payload:origin" && name.contains("[Suite:openshift/network/on-prem-disruptive]") && !name.contains("[Disabled:") && !name.contains("[Flaky]")`,
		},
		Parallelism:                1,
		TestTimeout:                20 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/disruptive",
		Description: templates.LongDesc(`
		The disruptive test suite.  Disruptive tests interrupt the cluster function such as by stopping/restarting the control plane or
		changing the global cluster configuration in a way that can affect other tests.
		`),
		Qualifiers: []string{
			withStandardEarlyTests(`name.contains("[Feature:EtcdRecovery]") || name.contains("[Feature:NodeRecovery]")`),
		},
		// Duration of the quorum restore test exceeds 60 minutes.
		TestTimeout:                90 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/build",
		Description: templates.LongDesc(`
		Tests that exercise the OpenShift build functionality.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests("name.contains('[Feature:Builds]')"),
		},
		Parallelism: 7,
		// TODO: Builds are really flaky right now, remove when we land perf updates and fix io on workers
		MaximumAllowedFlakes: 3,
		// Jenkins tests can take a really long time
		TestTimeout: 60 * time.Minute,
	},
	{
		Name: "openshift/templates",
		Description: templates.LongDesc(`
		Tests that exercise the OpenShift template functionality.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests("name.contains('[Feature:Templates]')"),
		},
		Parallelism: 1,
	},
	{
		Name: "openshift/image-registry",
		Description: templates.LongDesc(`
		Tests that exercise the OpenShift image-registry functionality.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests("name.contains('[sig-imageregistry]') && !name.contains('[Local]') && !name.contains('[Disruptive]') && !name.contains('[Serial]')"),
		},
	},
	{
		Name: "openshift/image-ecosystem",
		Description: templates.LongDesc(`
		Tests that exercise language and tooling images shipped as part of OpenShift.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests("name.contains('[Feature:ImageEcosystem]') && !name.contains('[Local]')"),
		},
		Parallelism: 7,
		TestTimeout: 20 * time.Minute,
	},
	{
		Name: "openshift/jenkins-e2e",
		Description: templates.LongDesc(`
		Tests that exercise the OpenShift / Jenkins integrations provided by the OpenShift Jenkins image/plugins and the Pipeline Build Strategy.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests("name.contains('[Feature:Jenkins]')"),
		},
		Parallelism: 4,
		TestTimeout: 20 * time.Minute,
	},
	{
		Name: "openshift/jenkins-e2e-rhel-only",
		Description: templates.LongDesc(`
		Tests that exercise the OpenShift / Jenkins integrations provided by the OpenShift Jenkins image/plugins and the Pipeline Build Strategy.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests("name.contains('[Feature:JenkinsRHELImagesOnly]')"),
		},
		Parallelism: 4,
		TestTimeout: 20 * time.Minute,
	},
	{
		Name: "openshift/scalability",
		Description: templates.LongDesc(`
		Tests that verify the scalability characteristics of the cluster. Currently this is focused on core performance behaviors and preventing regressions.
		`),
		Qualifiers: []string{
			"name.contains('[Suite:openshift/scalability')",
		},
		Parallelism: 1,
		TestTimeout: 20 * time.Minute,
	},
	{
		Name: "openshift/conformance-excluded",
		Description: templates.LongDesc(`
		Run only tests that are excluded from conformance. Makes identifying omitted tests easier.
		`),
		Qualifiers: []string{
			"!name.contains('[Suite:openshift/conformance/')",
		},
	},
	{
		Name: "openshift/test-cmd",
		Description: templates.LongDesc(`
		Run only tests for test-cmd.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests("name.contains('[Feature:LegacyCommandTests]')"),
		},
	},
	{
		Name: "openshift/csi",
		Description: templates.LongDesc(`
		Run tests for an CSI driver. The CSI driver tests are configured by two yaml file manifests.
		TEST_CSI_DRIVER_FILES environment variable must be a name of file with the upstream
		CSI driver test manifest. See
		https://github.com/openshift/kubernetes/blob/master/test/e2e/storage/external/README.md for
		required format of the file. Replace "master" with the OpenShift version you are testing
		against, e.g. "blob/release-4.17/test/..."
		TEST_OCP_CSI_DRIVER_FILES environment is optional and when set, must be a name of file
		with the OCP specific CSI driver test manifest. By specifying this file, the test suite will
		run the OCP specific tests in addition to the upstream tests. See
		https://github.com/openshift/origin/tree/main/test/extended/storage/csi for required format
		of the file. Replace "master" with the OpenShift version you are testing against, e.g.
		"blob/release-4.17/test/..."
		`),
		Qualifiers: []string{
			`name.contains("External Storage [Driver:") && !name.contains("[Disabled:") && !name.contains("[Flaky]") && !name.contains("[Disruptive]")`,
		},
	},
	{
		Name: "openshift/network/ipsec",
		Description: templates.LongDesc(`
		This test suite performs IPsec e2e tests covering control plane and data plane for east west and north south traffic scenarios.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/network/ipsec")`,
		},
		Parallelism: 1,
		TestTimeout: 20 * time.Minute,
	},
	{
		Name: "openshift/network/stress",
		Description: templates.LongDesc(`
		This test suite repeatedly verifies the networking function of the cluster in parallel to find flakes.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests(`!name.contains("[Feature:NetworkPolicy]") && !name.contains("[Serial:Self]") && name.contains("[Suite:openshift/conformance/") && name.contains("[sig-network]")`),
		},
		Parallelism: 60,
		Count:       12,
		TestTimeout: 20 * time.Minute,
	},
	{
		Name: "openshift/network/live-migration",
		Description: templates.LongDesc(`
		This test suite performs CNI live migration either from SDN to OVN-Kubernetes or OVN-Kubernetes to SDN.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/network/live-migration")`,
		},
		Count:                      1,
		TestTimeout:                4 * time.Hour,
		ClusterStabilityDuringTest: ginkgo.Stable,
	},
	{
		Name: "openshift/network/third-party",
		Description: templates.LongDesc(`
		The conformance testing suite for certified third-party CNI plugins.
		`),
		Qualifiers: []string{
			`source == "openshift:payload:hyperkube" && name.contains("[sig-network]") &&
				(name.contains("[Conformance]") ||
					(name.contains("NetworkPolicy") && !name.contains("named port")) ||
					name.contains("[Feature:IPv6DualStack]"))`,
		},
	},
	{
		Name: "openshift/network/virtualization",
		Description: templates.LongDesc(`
		The conformance testing suite for virtualization related features.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/network/virtualization")`,
		},
		Parallelism: 3,
	},
	{
		Name: "all",
		Description: templates.LongDesc(`
		Run all tests.
		`),
		Qualifiers: []string{
			`true`,
		},
	},
	{
		Name: "openshift/etcd/scaling",
		Description: templates.LongDesc(`
		This test suite runs vertical scaling tests to exercise the safe scale-up and scale-down of etcd members.
		`),
		Qualifiers: []string{
			// Exclude the etcd leader changes test — scaling operations cause expected leader elections
			// that exceed the test's thresholds.
			// Exclude the API LB late connections test — kube-apiservers on control plane machines being
			// deleted see late connections during termination, which this test was not designed for.
			// Exclude the OnDelete full control plane replacement test until https://redhat.atlassian.net/browse/OCPBUGS-111836
			// is fixed — its drains deadlock and leave the cluster broken for every test that follows.
			`(` + withStandardEarlyOrLateTests(`name.contains("[Suite:openshift/etcd/scaling") || name.contains("[Feature:EtcdVerticalScaling]")`) +
				`) && !name.contains("leader changes")` +
				` && !name.contains("API LBs follow /readyz of kube-apiserver and stop sending requests")` +
				` && !name.contains("is able to delete all masters with OnDelete strategy")`,
		},
		// etcd's vertical scaling test can take a while for apiserver rollouts to stabilize on the same revision
		TestTimeout:                60 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.SpotCheck,
		// node-lifecycle fails when nodes go NotReady outside of an MCO update. Replacing control plane machines
		// causes NotReady nodes for reasons unrelated to node health: deleted masters, and kubelets on other nodes
		// missing lease renewals while etcd membership churns and the API is slow.
		DisableMonitorTests: []string{"node-lifecycle"},
	},
	{
		Name: "openshift/etcd/recovery",
		Description: templates.LongDesc(`
		This test suite runs etcd recovery tests to exercise the safe restore process of etcd members.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests(`name.contains("[Suite:openshift/etcd/recovery") || name.contains("[Feature:EtcdRecovery]")`),
		},
		// etcd's restore test can take a while for apiserver rollouts to stabilize
		Parallelism:                1,
		TestTimeout:                120 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
		// Recovery deliberately removes static pods. Temporarily exclude the legacy monitor rather than
		// change its recovery detection, accepting the loss of its other invariants for this suite only.
		DisableMonitorTests: []string{"legacy-kube-apiserver-invariants"},
	},
	{
		Name: "openshift/etcd/certrotation",
		Description: templates.LongDesc(`
		This test suite runs etcd cert rotation tests to exercise the the automatic and manual certificate rotation.
		`),
		Qualifiers: []string{
			`(` + withStandardEarlyOrLateTests(`name.contains("[Suite:openshift/etcd/certrotation") || name.contains("[Feature:CertRotation]")`) +
				`) && !name.contains("leader changes")`,
		},
		TestTimeout:                60 * time.Minute,
		Parallelism:                1,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/kube-apiserver/rollout",
		Description: templates.LongDesc(`
		This test suite runs kube-apiserver rollout reliability.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests(`name.contains("[Suite:openshift/kube-apiserver/rollout")`),
		},
		TestTimeout:                90 * time.Minute,
		Parallelism:                1,
		ClusterStabilityDuringTest: ginkgo.Stable,
	},
	{
		Name: "openshift/nodes/realtime",
		Description: templates.LongDesc(`
		This test suite runs tests to validate realtime functionality on nodes.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/nodes/realtime")`,
		},
		TestTimeout: 30 * time.Minute,
	},
	{
		Name: "openshift/nodes/realtime/latency",
		Description: templates.LongDesc(`
		This test suite runs tests to validate realtime latency on nodes.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/nodes/realtime/latency")`,
		},
		TestTimeout: 30 * time.Minute,
	},
	{
		Name: "openshift/usernamespace",
		Description: templates.LongDesc(`
		This test suite runs tests to validate user namespace functionality.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/usernamespace")`,
		},
		TestTimeout: 60 * time.Minute,
	},
	{
		Name: "openshift/two-node",
		Description: templates.LongDesc(`
		This test suite runs tests to validate two-node.
		`),
		Qualifiers: []string{
			`(name.contains("[Suite:openshift/two-node") || name.contains("[OCPFeatureGate:DualReplica]") || name.contains("[OCPFeatureGate:HighlyAvailableArbiter]")) && !name.contains("[TNFMetrics]") && !name.contains("[TNFObservability]")`,
		},
		TestTimeout:                60 * time.Minute,
		Parallelism:                1, // Tests must run serially as they involve node reboots and fencing
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/two-node/tnf-observability",
		Description: templates.LongDesc(`
		This test suite validates TNF alert-agent status, registration repair, and health recovery.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/two-node]") && name.contains("[TNFObservability]") && name.contains("[Serial]")`,
		},
		TestTimeout:                30 * time.Minute,
		Parallelism:                1,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/two-node/tnf-metrics",
		Description: templates.LongDesc(`
		This test suite validates TNF metric transitions and recovery.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/two-node]") && name.contains("[TNFMetrics]") && name.contains("[Serial]")`,
		},
		TestTimeout:                30 * time.Minute,
		Parallelism:                1,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/topology-transitions/preflight",
		Description: templates.LongDesc(`
		This suite checks the expected preflight report for the configured topology
		transition without submitting a request. Requires MutableTopology and the
		TARGET_* topology and node-count variables.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/topology-transitions/preflight]") && name.contains("[OCPFeatureGate:MutableTopology]")`,
		},
		TestTimeout:                45 * time.Minute,
		Parallelism:                1,
		ClusterStabilityDuringTest: ginkgo.Stable,
	},
	{
		Name: "openshift/topology-transitions",
		Description: templates.LongDesc(`
		This suite runs a topology transition after the lane provisions nodes.
		Requires MutableTopology and the TARGET_* topology and node-count variables.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/topology-transitions]") && name.contains("[OCPFeatureGate:MutableTopology]")`,
		},
		TestTimeout:                195 * time.Minute,
		Parallelism:                1,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/topology-transitions/recovery",
		Description: templates.LongDesc(`
		This suite checks that the infrastructure transition resumes after a
		worker becomes schedulable again. Requires a fresh MutableTopology
		platform None fixture with three control-plane nodes and two workers,
		and the TARGET_* topology and node-count variables.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/topology-transitions/recovery]") && name.contains("[OCPFeatureGate:MutableTopology]")`,
		},
		TestTimeout:                60 * time.Minute,
		Parallelism:                1,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/bgp-vip",
		Description: templates.LongDesc(`
		Non-disruptive tests for BGP-based API and ingress VIP management on bare metal.
		`),
		Qualifiers: []string{
			`source == "openshift:payload:origin" && name.contains("[OCPFeatureGate:BGPBasedVIPManagement]") && !name.contains("[Disruptive]")`,
		},
		TestTimeout: 20 * time.Minute,
	},
	{
		Name: "openshift/bgp-vip/disruptive",
		Description: templates.LongDesc(`
		Disruptive tests for BGP-based API and ingress VIP management on bare metal:
		they cut one control plane node off its BGP peer and change the cluster-wide
		BGP peer configuration.
		`),
		Qualifiers: []string{
			`source == "openshift:payload:origin" && name.contains("[OCPFeatureGate:BGPBasedVIPManagement]") && name.contains("[Disruptive]")`,
		},
		TestTimeout:                30 * time.Minute,
		Parallelism:                1,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/workload-scheduling",
		Description: templates.LongDesc(`
		This test suite validates the workload-aware scheduling feature gates:
		the Workload and PodGroup APIs, gang scheduling, workload-aware
		preemption, and DRA resource claims shared across a PodGroup.

		These gates are Tech Preview, so the suite is empty on a cluster running
		the default feature set.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests(
				`name.contains("[Suite:openshift/workload-scheduling]") ||
				 name.contains("[FeatureGate:GenericWorkload]") ||
				 name.contains("[FeatureGate:DRAWorkloadResourceClaims]") ||
				 name.contains("[FeatureGate:TopologyAwareWorkloadScheduling]")`),
		},
		// The topology tests label nodes and add extended resources to them, so they
		// cannot share a cluster with each other.
		Parallelism: 1,
		TestTimeout: 45 * time.Minute,
	},
	{
		Name: "openshift/auth/external-oidc",
		Description: templates.LongDesc(`
		This test suite runs tests to validate cluster behavior when cluster authentication is configured to use an external OIDC provider.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/auth/external-oidc") && !name.contains("[Skipped]")`,
		},
		TestTimeout:                120 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/ote",
		Description: templates.LongDesc(`
		This test suite runs tests to validate OpenShift Test Extension features are working.
		`),
		Qualifiers: []string{
			`name.contains("[OTE]")`,
		},
		TestTimeout: 1 * time.Minute,
	},
	{
		Name: "openshift/test-image-stream-import-mode",
		Description: templates.LongDesc(`
		This test suite is to validate the ImageStreamImportMode feature.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/test-image-stream-import-mode")`,
		},
		TestTimeout:                120 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/nri",
		Description: templates.LongDesc(`
		This test suite validates the Node Resource Interface (NRI) integration:
		CRI-O serving the NRI socket, an NRI plugin registering and receiving
		pod/container events, and the plugin adjusting containers (environment,
		annotations, mounts, devices, cpuset) before they start.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/nri")`,
		},
		Parallelism:                1,
		TestTimeout:                30 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Stable,
	},
	{
		Name: "openshift/disruptive-longrunning",
		Description: templates.LongDesc(`
		Long-running disruptive test suite. Tests in this suite are disruptive (cause node reboots,
		configuration changes, or cluster-wide disruptions) and take significant time to complete.
		Multiple teams can use this suite for their long-running disruptive tests.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/disruptive-longrunning")`,
		},
		Parallelism:                1,
		TestTimeout:                90 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/nodes/isolated",
		Description: templates.LongDesc(`
		Node isolation test suite. Tests in this suite require exclusive access to a single
		worker node (custom MCP, kubelet config changes, drain operations) but do not perform
		cluster-wide configuration changes or full worker pool rollouts. A dedicated 3-node
		worker pool is provisioned at the start of the suite and tests run in parallel across
		pool nodes using the NodeResource scheduler.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/nodes/isolated")`,
		},
		Parallelism:                3,
		TestTimeout:                60 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/nodes/cnv",
		Description: templates.LongDesc(`
		This test suite runs node functionality tests that require CNV operator installation.
		Tests include Swap configuration, Audit Logging, autoSizing, and other CNV-dependent
		node features that validate kubelet and node-level behavior with CNV workloads.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/nodes/cnv")`,
		},
		TestTimeout:                40 * time.Minute,
		Parallelism:                1,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/tls-observed-config",
		Description: templates.LongDesc(`
		Tests that verify TLS configuration is properly propagated from the cluster
		APIServer to operator workloads. This includes ObservedConfig verification,
		deployment env var checks, and wire-level TLS enforcement for services that
		adopt the TLS config sync pattern (e.g. image-registry, controller-manager).
		The suite includes a disruptive config-change test that switches the cluster
		to Modern TLS profile and validates all targets.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests(`name.contains("[Suite:openshift/tls-observed-config]")`),
		},
		Parallelism:                1,
		TestTimeout:                90 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/dra-example",
		Description: templates.LongDesc(`
		Tests that exercise Dynamic Resource Allocation (DRA) functionality
		using the upstream dra-example-driver. Requires the driver to be
		pre-installed on the cluster.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests(`name.contains("[Suite:openshift/dra-example]") || name.contains("[Feature:DynamicResourceAllocation]")`),
		},
		Parallelism: 1,
		TestTimeout: 60 * time.Minute,
	},
	{
		Name: "openshift/pkiconfig",
		Description: templates.LongDesc(`
		Tests that verify PKI configuration is properly applied to cluster certificates.
		This includes validation of certificate key algorithms (RSA, ECDSA) and key sizes
		for service-ca and kube-apiserver certificates. The tests reconfigure PKI settings
		and trigger certificate regeneration, which causes temporary cluster disruption as
		apiserver pods restart to apply new certificates.
		`),
		Qualifiers: []string{
			withStandardEarlyOrLateTests(`name.contains("[Suite:openshift/pkiconfig]")`),
		},
		Parallelism:                1,
		TestTimeout:                90 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},
	{
		Name: "openshift/upgrade-validation/pre",
		Description: templates.LongDesc(`
		Run the pre-upgrade half of the state-persisting validation tests. These tests
		create resources that the post-upgrade counterparts verify and clean up, so
		they intentionally leave state behind.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/upgrade-validation") && name.contains("[PreChkUpgrade]")`,
		},
		Parallelism: 1,
	},
	{
		Name: "openshift/upgrade-validation/post",
		Description: templates.LongDesc(`
		Run the post-upgrade half of the state-persisting validation tests. These tests
		verify that resources created by openshift/upgrade-validation/pre survived the
		upgrade and clean them up.
		`),
		Qualifiers: []string{
			`name.contains("[Suite:openshift/upgrade-validation") && name.contains("[PstChkUpgrade]")`,
		},
		Parallelism: 1,
	},
	{
		Name: "openshift/apiserver-isolated",
		Description: templates.LongDesc(`
		Run apiserver disruptive long-running tests.
		`),
		Qualifiers: []string{
			`name.contains("[APIServer_Disruptive]")`,
		},
		Parallelism:                1,
		TestTimeout:                90 * time.Minute,
		ClusterStabilityDuringTest: ginkgo.Disruptive,
	},

	// ---------------------------------------------------------------------
	// Next Generation Test Suites (openshift/enhancements#2080) -- PoC.
	//
	// These suites select their members purely by the reserved "suite:<name>"
	// label emitted by suitelabel.Suites(...), rather than by "[Suite:...]"
	// substrings in the test name. Each registered suite maps 1:1 to the label
	// a test declares, so promoting a test between lifecycle stages (candidate
	// -> active -> stable) or rebalancing shards is just a label change on the
	// test -- no suite-definition edits required. "minimal" is the core,
	// unsharded suite; candidate/active/stable are shardable (active shown here
	// with two shards).
	// ---------------------------------------------------------------------
	{
		Name: "openshift/conformance/parallel/minimal",
		Description: templates.LongDesc(`
		Next-gen minimal suite: core GA functionality essential for cluster
		stability. Members opt in with suitelabel.Suites(...).
		`),
		Qualifiers: []string{
			suitelabel.Qualifier("openshift/conformance/parallel/minimal"),
		},
		Parallelism: 30,
	},
	{
		Name: "openshift/conformance/parallel/candidate-01",
		Description: templates.LongDesc(`
		Next-gen candidate suite (shard 01): new and informing tests. Runs only
		in dedicated periodic jobs while a test proves out.
		`),
		Qualifiers: []string{
			suitelabel.Qualifier("openshift/conformance/parallel/candidate-01"),
		},
		Parallelism: 30,
	},
	{
		Name: "openshift/conformance/parallel/active-01",
		Description: templates.LongDesc(`
		Next-gen active suite (shard 01): tests graduated from candidate.
		`),
		Qualifiers: []string{
			suitelabel.Qualifier("openshift/conformance/parallel/active-01"),
		},
		Parallelism: 30,
	},
	{
		Name: "openshift/conformance/parallel/active-02",
		Description: templates.LongDesc(`
		Next-gen active suite (shard 02): tests graduated from candidate.
		`),
		Qualifiers: []string{
			suitelabel.Qualifier("openshift/conformance/parallel/active-02"),
		},
		Parallelism: 30,
	},
	{
		Name: "openshift/conformance/parallel/stable-01",
		Description: templates.LongDesc(`
		Next-gen stable suite (shard 01): proven tests that gate payloads and
		periodics.
		`),
		Qualifiers: []string{
			suitelabel.Qualifier("openshift/conformance/parallel/stable-01"),
		},
		Parallelism: 30,
	},
}

// mergeParentQualifiers appends each suite's qualifiers to its declared parent
// suites, deduplicating so the same qualifier isn't added twice. It repeats
// until no new qualifiers are added, so transitive parent chains (grandchildren)
// propagate fully regardless of slice order.
func mergeParentQualifiers(suites []*ginkgo.TestSuite) {
	for {
		changed := false
		for _, child := range suites {
			for _, parentName := range child.Parents {
				for _, parent := range suites {
					if parent.Name == parentName {
						existing := make(map[string]bool, len(parent.Qualifiers))
						for _, q := range parent.Qualifiers {
							existing[q] = true
						}
						for _, q := range child.Qualifiers {
							if !existing[q] {
								parent.Qualifiers = append(parent.Qualifiers, q)
								changed = true
							}
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}
}

func withExcludedTestsFilter(baseExpr string) string {
	filter := ""
	for i, s := range extensions.ExcludedTests {
		if i > 0 {
			filter += " && "
		}
		filter += fmt.Sprintf("!name.contains('%s')", s)
	}

	if baseExpr != "" {
		return fmt.Sprintf("(%s) && (%s)", baseExpr, filter)
	}
	return filter
}
