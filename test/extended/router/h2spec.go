package router

import (
	"context"
	"fmt"
	"html"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	e2e "k8s.io/kubernetes/test/e2e/framework"
	e2eendpointslice "k8s.io/kubernetes/test/e2e/framework/endpointslice"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"
	admissionapi "k8s.io/pod-security-admission/api"
	utilnet "k8s.io/utils/net"
	"k8s.io/utils/ptr"

	securityv1 "github.com/openshift/api/security/v1"

	"github.com/openshift/origin/test/extended/router/h2spec"
	exutil "github.com/openshift/origin/test/extended/util"
)

const h2specDialTimeoutInSeconds = 30

// h2specHAProxyPort is the port HAProxy listens on, and the h2spec-haproxy
// service exposes, for h2spec to connect to.
const h2specHAProxyPort = 8443

// h2specTransportRetries is how many times an h2spec run that produced no
// report, or a test case that failed with a transport error, is retried before
// the failure is reported.
const h2specTransportRetries = 2

type h2specFailingTest struct {
	TestCase   *h2spec.JUnitTestCase
	TestNumber int
}

var _ = g.Describe("[sig-network-edge][Conformance][Area:Networking][Feature:Router][apigroup:route.openshift.io]", func() {
	defer g.GinkgoRecover()

	var oc = exutil.NewCLIWithPodSecurityLevel("router-h2spec", admissionapi.LevelBaseline)

	// this hook must be registered before the framework namespace teardown
	// hook
	g.AfterEach(func() {
		if g.CurrentSpecReport().Failed() {
			exutil.DumpPodLogsStartingWith("h2spec", oc)
		}
	})

	// h2spec validates the HTTP/2 implementation of the HAProxy shipped in the
	// payload, so it connects straight to the HAProxy service. Cloud load
	// balancers, DNS and the router are intentionally left out of the path:
	// they don't interpret HTTP/2 frames and only add transport-level noise.
	g.Describe("The HAProxy router", func() {
		g.It("should pass the h2spec conformance tests [apigroup:authorization.openshift.io][apigroup:user.openshift.io][apigroup:security.openshift.io][apigroup:operator.openshift.io]", func() {
			g.By("Locating the router image reference")
			routerImage, err := exutil.FindRouterImage(oc)
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Locating the canary image reference")
			canaryImage, err := getCanaryImage(oc)
			o.Expect(err).NotTo(o.HaveOccurred())

			err = oc.AsAdmin().Run("adm", "policy", "add-scc-to-user").Args("restricted", "-n", oc.Namespace(), "-z", "default").Execute()
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to provide the default namespace SA with access to the restricted SCC")

			err = exutil.WaitForUserBeAuthorized(oc, "system:serviceaccount:"+oc.Namespace()+":default",
				&authorizationv1.ResourceAttributes{
					Namespace: oc.Namespace(),
					Verb:      "use",
					Group:     securityv1.GroupName,
					Resource:  "securitycontextconstraints",
					Name:      "restricted"},
			)
			o.Expect(err).NotTo(o.HaveOccurred())

			// HAProxy must listen on every IP family of the service network,
			// otherwise probes and h2spec cannot reach it on IPv6 single-stack
			// clusters. A separate IPv6 bind with v6only is used because
			// binding :: may fail where IPv6 is disabled.
			hasIPv4, hasIPv6, err := serviceNetworkIPFamilies(oc)
			o.Expect(err).NotTo(o.HaveOccurred())
			var binds []string
			if hasIPv4 {
				binds = append(binds, fmt.Sprintf("bind *:%d ssl crt /tmp/bundle.pem alpn h2", h2specHAProxyPort))
			}
			if hasIPv6 {
				binds = append(binds, fmt.Sprintf("bind :::%d ssl crt /tmp/bundle.pem alpn h2 v6only", h2specHAProxyPort))
			}
			o.Expect(binds).NotTo(o.BeEmpty(), "service network has no IPv4 nor IPv6 CIDR")

			g.By("Creating h2spec test service config")
			ns := oc.KubeFramework().Namespace.Name
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name: "h2spec-haproxy-config",
				},
				Data: map[string]string{
					"haproxy.config": `
global
	daemon
	log stdout local0
	nbthread 4
	tune.ssl.default-dh-param 2048
	tune.ssl.capture-buffer-size 1
defaults
	mode http
	timeout connect 5s
	timeout client 30s
	timeout client-fin 1s
	timeout server 30s
	timeout server-fin 1s
	timeout http-request 10s
	timeout http-keep-alive 300s
	option http-buffer-request
	log-format "%ci:%cp [%tr] %ft %ST %B %Tt %tsc body:%[capture.req.hdr(0)] request:%r"
frontend fe_proxy_tls
	option http-buffer-request
	declare capture request len 40000
	http-request capture req.body id 0
	log global
	` + strings.Join(binds, "\n\t") + `
	default_backend haproxy-availability-ok
backend haproxy-availability-ok
	errorfile 503 /etc/haproxy/errorfile
	http-request deny deny_status 200
`,
					"errorfile": `
HTTP/1.1 200 OK
Content-Length: 8192
Cache-Control: max-age=28800
Content-Type: text/plain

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
BFNBRELPe53ZdLKWpf2Sr96vRPRNw
`,
				},
			}

			adminKubeClient := oc.AdminKubeClient()

			_, err = adminKubeClient.CoreV1().ConfigMaps(ns).Create(context.Background(), configMap, metav1.CreateOptions{})
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Creating h2spec test service h2spec-haproxy pod")
			routerPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "h2spec-haproxy",
					Labels: map[string]string{
						"app": "h2spec-haproxy",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Image:           routerImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Name:            "router",
							Command:         []string{"sleep"},
							Args:            []string{"infinity"},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "config",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "h2spec-haproxy-config",
									},
								},
							},
						},
						{
							Name: "cert",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: "serving-cert-h2spec",
								},
							},
						},
					},
				},
			}
			err = applyHAProxySidecarToPod(context.Background(), oc, &routerPod.Spec)
			o.Expect(err).NotTo(o.HaveOccurred())

			i := slices.IndexFunc(routerPod.Spec.InitContainers, func(c corev1.Container) bool { return c.Name == "haproxy" })
			o.Expect(i).To(o.BeNumerically(">=", 0), "router-default has no haproxy sidecar init container")

			haproxyContainer := &routerPod.Spec.InitContainers[i]
			haproxyContainer.Command = []string{"/bin/bash", "-c"}
			haproxyContainer.Args = []string{
				"set -e; cat /etc/serving-cert/tls.key /etc/serving-cert/tls.crt > /tmp/bundle.pem; haproxy -f /etc/haproxy/haproxy.config -db",
			}
			if secctx := haproxyContainer.SecurityContext; secctx != nil {
				secctx.ReadOnlyRootFilesystem = ptr.To(false)
			}
			haproxyContainer.Ports = []corev1.ContainerPort{{
				ContainerPort: 8443,
				Protocol:      corev1.ProtocolTCP,
			}}
			probe := &corev1.Probe{
				FailureThreshold: 3,
				ProbeHandler: corev1.ProbeHandler{
					TCPSocket: &corev1.TCPSocketAction{
						Port: intstr.FromInt(8443),
					},
				},
				InitialDelaySeconds: 5,
				PeriodSeconds:       5,
				SuccessThreshold:    1,
			}
			haproxyContainer.ReadinessProbe = probe.DeepCopy()
			haproxyContainer.LivenessProbe = probe.DeepCopy()
			haproxyContainer.StartupProbe = probe.DeepCopy()
			haproxyContainer.VolumeMounts = []corev1.VolumeMount{
				{
					MountPath: "/etc/serving-cert",
					Name:      "cert",
				},
				{
					MountPath: "/etc/haproxy",
					Name:      "config",
				},
			}

			_, err = adminKubeClient.CoreV1().Pods(ns).Create(context.Background(), routerPod, metav1.CreateOptions{})
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Creating h2spec test service object")

			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: "h2spec-haproxy",
					Annotations: map[string]string{
						"service.beta.openshift.io/serving-cert-secret-name": "serving-cert-h2spec",
					},
				},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{
						"app": "h2spec-haproxy",
					},
					Ports: []corev1.ServicePort{
						{
							Port:       8443,
							Name:       "https",
							TargetPort: intstr.FromInt(8443),
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			}

			_, err = adminKubeClient.CoreV1().Services(ns).Create(context.Background(), service, metav1.CreateOptions{})
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Creating h2spec test service h2spec pod")

			h2specPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "h2spec",
					Labels: map[string]string{
						"app": "h2spec",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:    "h2spec",
							Image:   canaryImage,
							Command: []string{"sleep"},
							Args:    []string{"infinity"},
						},
					},
				},
			}

			_, err = adminKubeClient.CoreV1().Pods(ns).Create(context.Background(), h2specPod, metav1.CreateOptions{})
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Waiting for the h2spec pods and the h2spec-haproxy service endpoint to be ready")
			// Ready, not just Running: the HAProxy sidecar only listens once the
			// serving cert is mounted and its probes pass. The endpoint check
			// avoids dialing the service before the ready pod is published.
			e2e.ExpectNoError(e2epod.WaitTimeoutForPodReadyInNamespace(context.TODO(), adminKubeClient, "h2spec-haproxy", ns, 5*time.Minute))
			e2e.ExpectNoError(e2epod.WaitForPodNameRunningInNamespace(context.TODO(), adminKubeClient, "h2spec", ns))
			e2e.ExpectNoError(e2eendpointslice.WaitForEndpointCount(context.TODO(), adminKubeClient, ns, "h2spec-haproxy", 1))

			host := fmt.Sprintf("%s.%s.svc", service.Name, ns)

			// ROUTER_H2SPEC_SAMPLE when set runs the
			// conformance tests for N iterations to
			// identify flaking tests.
			//
			// This should be enabled in development every
			// time we consume any new version of haproxy
			// be that a major, minor or a micro update to
			// continuously validate the set of test case
			// IDs that fail.
			if iterations := lookupEnv("ROUTER_H2SPEC_SAMPLE", ""); iterations != "" {
				n, err := strconv.Atoi(iterations)
				o.Expect(err).NotTo(o.HaveOccurred())
				o.Expect(n).To(o.BeNumerically(">", 0))
				runConformanceTestsAndLogAggregateFailures(oc, host, "h2spec", n)
				return
			}

			failures, err := runConformanceTests(oc, host, "h2spec", h2specTransportRetries)
			o.Expect(err).NotTo(o.HaveOccurred())
			failureCount := len(failures)

			g.By("Analyzing results")
			// https://github.com/haproxy/haproxy/issues/471#issuecomment-591420924
			//
			// 5. Streams and Multiplexing
			//   5.4. Error Handling
			//     5.4.1. Connection Error Handling
			//       using source address 10.131.0.37:34742
			//       × 2: Sends an invalid PING frame to receive GOAWAY frame
			//         -> An endpoint that encounters a connection error SHOULD first send a GOAWAY frame
			//            Expected: GOAWAY Frame (Error Code: PROTOCOL_ERROR)
			//              Actual: Connection closed
			//
			// 6. Frame Definitions
			//   6.9. WINDOW_UPDATE
			//     6.9.1. The Flow-Control Window
			//       using source address 10.131.0.37:34816
			//       × 2: Sends multiple WINDOW_UPDATE frames increasing the flow control window to above 2^31-1
			//         -> The endpoint MUST sends a GOAWAY frame with a FLOW_CONTROL_ERROR code.
			//            Expected: GOAWAY Frame (Error Code: FLOW_CONTROL_ERROR)
			//              Actual: Connection closed
			//
			// 147 tests, 145 passed, 0 skipped, 2 failed
			knownFailures := map[string]bool{
				// In HAProxy 2.2 these two tests
				// fail/flake:
				//
				//    "http2/5.4.1.2": true,
				//    "http2/6.9.1.2": true,
				//
				// Using HAProxy 2.6 and 2.8 I have
				// temporarily run this test setting
				// ROUTER_H2SPEC_SAMPLE=100 (which
				// would ordinarily be 1) and I have
				// not observed either of these
				// failures.
			}
			for _, f := range failures {
				if _, exists := knownFailures[f.ID()]; exists {
					failureCount -= 1
					e2e.Logf("TestCase ID: %q is a known failure; ignoring", f.ID())
				} else {
					e2e.Logf("TestCase ID: %q (%q) ****FAILED**** (%s, %ss): %s", f.ID(), f.TestCase.ClassName, f.Kind(), f.TestCase.Time, f.Reason())
				}
			}
			o.Expect(failureCount).Should(o.BeZero(), "expected zero failures")
		})
	})
})

func failingTests(testSuites []*h2spec.JUnitTestSuite) []h2specFailingTest {
	var failures []h2specFailingTest

	for _, ts := range testSuites {
		for i := 0; i < ts.Tests && i < len(ts.TestCases); i++ {
			if failed(ts.TestCases[i]) {
				failures = append(failures, h2specFailingTest{
					TestNumber: i + 1,
					TestCase:   ts.TestCases[i],
				})
			}
		}
	}

	return failures
}

func failed(tc *h2spec.JUnitTestCase) bool {
	return tc.Error != nil || tc.Failure != nil
}

// rerunTransportFailures re-runs, up to the given number of attempts, only the
// test cases that failed with a transport error. It returns protocol failures
// as they are, plus the transport failures that never passed on a re-run. A
// transport failure that turns into a protocol failure on a re-run is returned
// as the later.
//
// Protocol failures are never re-run: a flaky HTTP/2 implementation is a bug
// we want to see, while a dropped connection says nothing about HTTP/2.
func rerunTransportFailures(oc *exutil.CLI, host, podName string, failures []h2specFailingTest, attempts int) []h2specFailingTest {
	var remaining, pending []h2specFailingTest
	for _, f := range failures {
		if f.IsTransportError() {
			pending = append(pending, f)
		} else {
			remaining = append(remaining, f)
		}
	}

	for attempt := 1; attempt <= attempts && len(pending) > 0; attempt++ {
		sections := make([]string, 0, len(pending))
		for _, f := range pending {
			e2e.Logf("TestCase ID: %q failed with a transport error after %ss: %s; re-running (attempt %d/%d)", f.ID(), f.TestCase.Time, f.Reason(), attempt, attempts)
			sections = append(sections, f.Section())
		}

		testSuites, err := runH2spec(oc, host, podName, sections...)
		if err != nil {
			e2e.Logf("error re-running transport failures: %v", err)
			continue
		}

		// A partial run renumbers test cases, so match them by group and
		// description instead of by position.
		rerun := map[string]*h2spec.JUnitTestCase{}
		for _, ts := range testSuites {
			for _, tc := range ts.TestCases {
				rerun[tc.Package+"\x00"+tc.ClassName] = tc
			}
		}

		var stillPending []h2specFailingTest
		for _, f := range pending {
			tc, found := rerun[f.TestCase.Package+"\x00"+f.TestCase.ClassName]
			switch {
			case !found:
				e2e.Logf("TestCase ID: %q is missing from the re-run results", f.ID())
				stillPending = append(stillPending, f)
			case tc.Skipped != nil:
				e2e.Logf("TestCase ID: %q was skipped on re-run", f.ID())
				stillPending = append(stillPending, f)
			case !failed(tc):
				e2e.Logf("TestCase ID: %q passed on re-run; ignoring the previous transport error", f.ID())
			default:
				f.TestCase = tc
				if f.IsTransportError() {
					stillPending = append(stillPending, f)
				} else {
					remaining = append(remaining, f)
				}
			}
		}
		pending = stillPending
	}

	return append(remaining, pending...)
}

// runConformanceTests runs the whole h2spec suite and returns the failing test
// cases. A run that produces no report, e.g. because h2spec aborts when it
// cannot dial, is retried up to the given number of times. Test cases that fail
// with a transport error are then re-run, see rerunTransportFailures.
func runConformanceTests(oc *exutil.CLI, host, podName string, retries int) ([]h2specFailingTest, error) {
	var testSuites []*h2spec.JUnitTestSuite
	var err error
	for attempt := 1; attempt <= retries+1; attempt++ {
		testSuites, err = runH2spec(oc, host, podName)
		if err == nil {
			break
		}
		e2e.Logf("h2spec run %d/%d failed: %v", attempt, retries+1, err)
	}
	if err != nil {
		return nil, err
	}
	return rerunTransportFailures(oc, host, podName, failingTests(testSuites), retries), nil
}

// runH2spec runs h2spec once and returns its decoded results, or an error if
// the run did not produce a usable report. It does not retry: retries are the
// caller's decision, so that they are bounded and logged in one place. When
// sections are given, only these test cases or groups run, e.g. "http2/6.9.2/1".
func runH2spec(oc *exutil.CLI, host, podName string, sections ...string) ([]*h2spec.JUnitTestSuite, error) {
	g.By("Running the h2spec CLI test")

	// this is the output file in the pod
	outputFile := "/tmp/h2spec-results"

	// h2spec exits with non-zero if _any_ test in the suite fails, so its
	// exit code is only logged: the report is what tells if the suite ran.
	//
	// h2spec aborts without writing a report if it cannot dial for a test
	// case, so remove the previous report to not read stale results.
	cmd := fmt.Sprintf("rm -f %q; %s", outputFile, h2specCommand(h2specDialTimeoutInSeconds, host, h2specHAProxyPort, outputFile, sections...))
	output, err := e2eoutput.RunHostCmd(oc.Namespace(), podName, cmd)
	if err != nil {
		e2e.Logf("error running h2spec: %v, but checking on result content", err)
	} else {
		e2e.Logf("h2spec results\n%s", output)
	}

	g.By("Copying results")
	data, err := e2eoutput.RunHostCmd(oc.Namespace(), podName, fmt.Sprintf("cat %q", outputFile))
	if err != nil {
		return nil, fmt.Errorf("error copying results: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("results file is zero length")
	}

	g.By("Decoding results")
	testSuites, err := h2spec.DecodeJUnitReport(strings.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("error decoding results: %w", err)
	}
	if len(testSuites) == 0 {
		return nil, fmt.Errorf("results have no test suites")
	}

	return testSuites, nil
}

func runConformanceTestsAndLogAggregateFailures(oc *exutil.CLI, host, podName string, iterations int) {
	sortKeys := func(m map[string]int) []string {
		var index []string
		for k := range m {
			index = append(index, k)
		}
		sort.Strings(index)
		return index
	}

	printFailures := func(prefix string, m map[string]int) {
		for _, id := range sortKeys(m) {
			e2e.Logf("%sTestCase ID: %q, cumulative failures: %v", prefix, id, m[id])
		}
	}

	failuresByTestCaseID := map[string]int{}

	for i := 1; i <= iterations; i++ {
		testResults, err := runH2spec(oc, host, podName)
		if err != nil {
			e2e.Logf("%s", err.Error())
			continue
		}
		failures := failingTests(testResults)
		e2e.Logf("Iteration %v/%v: had %v failures", i, iterations, len(failures))

		// Aggregate any new failures
		for _, f := range failures {
			failuresByTestCaseID[fmt.Sprintf("%s (%s)", f.ID(), f.Kind())]++
		}

		// Dump the current state at every iteration should
		// you wish to interrupt/abort the running test.
		printFailures("\t", failuresByTestCaseID)
	}

	e2e.Logf("Sampling completed: %v test cases failed", len(failuresByTestCaseID))
	printFailures("\t", failuresByTestCaseID)
}

func getHostnameForRoute(oc *exutil.CLI, routeName string) (string, error) {
	var hostname string
	ns := oc.KubeFramework().Namespace.Name
	if err := wait.Poll(time.Second, changeTimeoutSeconds*time.Second, func() (bool, error) {
		route, err := oc.RouteClient().RouteV1().Routes(ns).Get(context.Background(), routeName, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Error getting hostname for route %q: %v", routeName, err)
			return false, err
		}
		if len(route.Status.Ingress) == 0 || len(route.Status.Ingress[0].Host) == 0 {
			return false, nil
		}
		hostname = route.Status.Ingress[0].Host
		return true, nil
	}); err != nil {
		return "", err
	}
	return hostname, nil
}

// h2specCommand builds the h2spec command line. The port must always be given:
// with --tls, h2spec defaults to 443.
func h2specCommand(timeout int, hostname string, port int, results string, sections ...string) string {
	cmd := fmt.Sprintf("ingress-operator h2spec --timeout=%v --tls --insecure --strict --host=%q --port=%d --junit-report=%q", timeout, hostname, port, results)
	for _, section := range sections {
		cmd += fmt.Sprintf(" %q", section)
	}
	return cmd
}

func (f h2specFailingTest) ID() string {
	return fmt.Sprintf("%s.%d", f.TestCase.Package, f.TestNumber)
}

// Section returns the test case identifier in the format h2spec accepts as an
// argument to run only this test case.
func (f h2specFailingTest) Section() string {
	return fmt.Sprintf("%s/%d", f.TestCase.Package, f.TestNumber)
}

// Reason returns the failure message reported by h2spec.
func (f h2specFailingTest) Reason() string {
	var content string
	switch {
	case f.TestCase.Failure != nil:
		content = f.TestCase.Failure.Content
	case f.TestCase.Error != nil:
		content = f.TestCase.Error.Content
	}
	return strings.TrimSpace(html.UnescapeString(content))
}

// IsTransportError reports whether the test case failed before h2spec could
// reach a protocol verdict, e.g. a dial timeout or the connection being closed
// during the HTTP/2 handshake.
//
// h2spec reports protocol verdicts as "<expected...>\n<actual>", so they always
// span multiple lines, while transport errors are single-line Go errors. Its
// JUnit reporter writes both as <error>, so the line count is the only
// discriminator available.
func (f h2specFailingTest) IsTransportError() bool {
	return f.TestCase.Failure == nil && f.TestCase.Error != nil && !strings.Contains(f.Reason(), "\n")
}

func (f h2specFailingTest) Kind() string {
	if f.IsTransportError() {
		return "transport error"
	}
	return "protocol failure"
}

// serviceNetworkIPFamilies reports which IP families the cluster service
// network uses.
func serviceNetworkIPFamilies(oc *exutil.CLI) (hasIPv4, hasIPv6 bool, err error) {
	network, err := oc.AdminOperatorClient().OperatorV1().Networks().Get(context.Background(), "cluster", metav1.GetOptions{})
	if err != nil {
		return false, false, fmt.Errorf("failed to get network config: %w", err)
	}
	for _, cidr := range network.Spec.ServiceNetwork {
		if utilnet.IsIPv6CIDRString(cidr) {
			hasIPv6 = true
		} else {
			hasIPv4 = true
		}
	}
	return hasIPv4, hasIPv6, nil
}

func lookupEnv(key, defaultVal string) string {
	if val, ok := os.LookupEnv(key); ok {
		return val
	}
	return defaultVal
}
