package extensions

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/openshift-eng/openshift-tests-extension/pkg/dbtime"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	g "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
	originVersion "github.com/openshift/origin/pkg/version"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"golang.org/x/mod/semver"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	k8simage "k8s.io/kubernetes/test/utils/image"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openshift/origin/pkg/clioptions/clusterdiscovery"
	"github.com/openshift/origin/pkg/clioptions/imagesetup"
	"github.com/openshift/origin/pkg/clioptions/upgradeoptions"
	exutil "github.com/openshift/origin/test/extended/util"
	"github.com/openshift/origin/test/extended/util/image"
)

// InitializeOpenShiftTestsExtensionFramework creates and initializes the extension registry with the origin tests extension.
func InitializeOpenShiftTestsExtensionFramework() (*extension.Registry, *extension.Extension, error) {
	// Create the origin extension
	ov := originVersion.Get()
	originExtension := &Extension{
		Extension: &extension.Extension{
			Component: extension.Component{
				Product: "openshift",
				Kind:    "payload",
				Name:    "origin",
			},
			APIVersion: extension.CurrentExtensionAPIVersion,
		},
		Source: Source{
			Source: &extension.Source{
				Commit:       ov.GitCommit,
				GitTreeState: ov.GitTreeState,
				BuildDate:    ov.BuildDate,
				SourceURL:    "https://github.com/openshift/origin",
			},
			SourceBinary: os.Args[0],
			SourceImage:  "tests",
		},
	}

	// Create our registry of openshift-tests extensions
	extensionRegistry := extension.NewRegistry()
	extensionRegistry.Register(originExtension.Extension)

	err := clusterdiscovery.InitCSITests()
	if err != nil {
		return nil, nil, err
	}

	// Build our specs from ginkgo
	specs, err := g.BuildExtensionTestSpecsFromOpenShiftGinkgoSuite()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build extension test specs: %w", err)
	}

	klog.Infof("Found %d test specs", len(specs))
	// Filter out kube tests (while retaining CSI tests), vendor filtering isn't working within origin
	csiPrefix := "External Storage"
	specs = specs.Select(func(spec *extensiontests.ExtensionTestSpec) bool {
		// The CSI tests all have the same prefix, and we need to retain them all
		if strings.HasPrefix(spec.Name, csiPrefix) {
			return true
		}
		for _, cl := range spec.CodeLocations {
			// If there is a CodeLocation for origin, that isn't simply "framework" it is not a vendored test
			if strings.Contains(cl, "github.com/openshift/origin/") &&
				!strings.Contains(cl, "github.com/openshift/origin/test/extended/util/framework.go") {
				return true
			}
		}
		return false
	})
	klog.Infof("%d test specs remain, after filtering out k8s", len(specs))

	// Filter out tests that are always disabled based on name matching
	specs = filterOutDisabledSpecs(specs)
	// Add environment selectors that include or exclude tests in specific environments
	addEnvironmentSelectors(specs)
	addLabelsToSpecs(specs)
	appendSuiteNames(specs)

	// frameworkInitError stores any error that occurs during framework initialization.
	// Since ginkgo.Fail() doesn't work in AddBeforeAll context, we store the error
	// and check it in AddBeforeEach where ginkgo.Fail() works properly.
	var frameworkInitError error

	specs.AddBeforeAll(func() {
		config, err := clusterdiscovery.DecodeProvider(os.Getenv("TEST_PROVIDER"), false, false, nil)
		if err != nil {
			frameworkInitError = fmt.Errorf("unable to decode test provider: %v", err)
			return
		}
		if err := clusterdiscovery.InitializeTestFramework(exutil.TestContext, config, false); err != nil {
			frameworkInitError = fmt.Errorf("unable to initialize test framework (cluster may be unavailable): %v", err)
			return
		}
		// Redact the bearer token exposure
		testContextString := fmt.Sprintf("%#v", exutil.TestContext)
		redactedTestContext := exutil.RedactBearerToken(testContextString)
		klog.V(4).Infof("Loaded test configuration: %s", redactedTestContext)

		exutil.TestContext.ReportDir = os.Getenv("TEST_JUNIT_DIR")

		image.InitializeImages(os.Getenv("KUBE_TEST_REPO"))

		if err := imagesetup.VerifyImages(); err != nil {
			frameworkInitError = fmt.Errorf("unable to verify images: %v", err)
			return
		}

		// Handle upgrade options
		upgradeOptionsYAML := os.Getenv("TEST_UPGRADE_OPTIONS")
		upgradeOptions, err := upgradeoptions.NewUpgradeOptionsFromYAML(upgradeOptionsYAML)
		if err != nil {
			frameworkInitError = fmt.Errorf("unable to parse upgrade options: %v", err)
			return
		}

		if err := upgradeOptions.SetUpgradeGlobals(); err != nil {
			frameworkInitError = fmt.Errorf("unable to set upgrade globals: %v", err)
			return
		}
	})

	// Check for framework initialization errors before each test.
	// This ensures each test produces proper JUnit output when init fails,
	// and allows other test binaries to continue running.
	specs.AddBeforeEach(func(_ extensiontests.ExtensionTestSpec) {
		if frameworkInitError != nil {
			ginkgo.Fail(fmt.Sprintf("FRAMEWORK INITIALIZATION FAILED: %v", frameworkInitError))
		}
	})

	originExtension.Extension.AddSpecs(specs)

	return extensionRegistry, originExtension.Extension, nil
}

// TestBinary implements the openshift-tests extension interface (Info, ListTests, RunTests, etc).
type TestBinary struct {
	// The payload image tag in which an external binary path can be found
	imageTag string
	// The binary path to extract from the image
	binaryPath string
	// The architectures where the binary is available. An empty list means all architectures.
	architectures []string

	// Cache the info after gathering it
	info *Extension
}

// UnpermittedExtension describes a discovered non-payload extension that is not permitted by any TestExtensionAdmission.
// Used to generate a synthetic skip test.
type UnpermittedExtension struct {
	Namespace   string
	ImageStream string
	Tag         string
	Component   string
}

// nonPayloadSource describes a discovered ImageStreamTag that advertises an extension binary (permitted or not).
type nonPayloadSource struct {
	Namespace   string
	ImageStream string
	Tag         string
	ImageRef    string
	BinaryPath  string
	Component   string
	BinaryArgs  string
}

// ImageSet maps a Kubernetes image ID to its corresponding configuration.
// It represents a collection of container images with their registry, name, and version.
type ImageSet map[k8simage.ImageID]k8simage.Config

// Image represents a single container image generated by the "images" command.
type Image struct {
	Index    int    `json:"index"`
	Registry string `json:"registry"`
	Name     string `json:"name"`
	Version  string `json:"version"`
}

// extensionBinaries is the registry of additional test binaries to use as extension tests. Members
// of the registry must be part of the release payload.
var extensionBinaries = []TestBinary{
	// Self reference for origin's own internal extension
	{
		imageTag:   "tests",
		binaryPath: os.Args[0],
	},

	// Extensions in other payload images
	{
		imageTag:   "aws-machine-controllers",
		binaryPath: "/machine-api-provider-aws-tests-ext.gz",
	},
	{
		imageTag:   "cli",
		binaryPath: "/usr/bin/oc-tests-ext.gz",
	},
	{
		imageTag:   "cloud-credential-operator",
		binaryPath: "/usr/bin/cloud-credential-tests-ext.gz",
	},
	{
		imageTag:   "cluster-authentication-operator",
		binaryPath: "/usr/bin/cluster-authentication-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-baremetal-operator",
		binaryPath: "/usr/bin/cluster-baremetal-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-capi-operator",
		binaryPath: "/usr/bin/cluster-capi-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-cloud-controller-manager-operator",
		binaryPath: "/usr/bin/cloud-controller-manager-aws-tests-ext.gz",
	},
	{
		imageTag:   "cluster-cloud-controller-manager-operator",
		binaryPath: "/usr/bin/cloud-controller-manager-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-config-operator",
		binaryPath: "/usr/bin/cluster-config-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-control-plane-machine-set-operator",
		binaryPath: "/cluster-control-plane-machine-set-operator-ext.gz",
	},
	{
		imageTag:   "cluster-dns-operator",
		binaryPath: "/usr/bin/cluster-dns-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-etcd-operator",
		binaryPath: "/usr/bin/cluster-etcd-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-image-registry-operator",
		binaryPath: "/usr/bin/cluster-image-registry-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-ingress-operator",
		binaryPath: "/usr/bin/cluster-ingress-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-kube-apiserver-operator",
		binaryPath: "/usr/bin/cluster-kube-apiserver-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-kube-controller-manager-operator",
		binaryPath: "/usr/bin/cluster-kube-controller-manager-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-kube-scheduler-operator",
		binaryPath: "/usr/bin/cluster-kube-scheduler-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-kube-storage-version-migrator-operator",
		binaryPath: "/usr/bin/cluster-kube-storage-version-migrator-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-machine-approver",
		binaryPath: "/usr/bin/cluster-machine-approver-tests-ext.gz",
	},
	{
		imageTag:   "cluster-monitoring-operator",
		binaryPath: "/usr/bin/cluster-monitoring-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-node-tuning-operator",
		binaryPath: "/usr/bin/cluster-node-tuning-operator-test-ext.gz",
	},
	{
		imageTag:   "cluster-openshift-apiserver-operator",
		binaryPath: "/usr/bin/cluster-openshift-apiserver-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-openshift-controller-manager-operator",
		binaryPath: "/usr/bin/cluster-openshift-controller-manager-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-storage-operator",
		binaryPath: "/usr/bin/cluster-storage-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-network-operator",
		binaryPath: "/usr/bin/cluster-network-operator-tests-ext.gz",
	},
	{
		imageTag:   "cluster-version-operator",
		binaryPath: "/usr/bin/cluster-version-operator-tests.gz",
	},
	{
		imageTag:   "hyperkube",
		binaryPath: "/usr/bin/k8s-tests-ext.gz",
	},
	{
		imageTag:   "insights-operator",
		binaryPath: "/usr/bin/insights-operator-tests.gz",
	},
	{
		imageTag:   "keepalived-ipfailover",
		binaryPath: "/usr/bin/ipfailover-tests-ext.gz",
	},
	{
		imageTag:   "machine-api-operator",
		binaryPath: "/machine-api-tests-ext.gz",
	},
	{
		imageTag:   "machine-config-operator",
		binaryPath: "/usr/bin/machine-config-tests-ext.gz",
	},
	{
		imageTag:   "oauth-apiserver",
		binaryPath: "/usr/bin/oauth-apiserver-tests-ext.gz",
	},
	{
		imageTag:   "olm-operator-controller",
		binaryPath: "/usr/bin/olmv1-tests-ext.gz",
	},
	{
		imageTag:   "openshift-apiserver",
		binaryPath: "/usr/bin/openshift-apiserver-tests-ext.gz",
	},
	{
		imageTag:   "openshift-controller-manager",
		binaryPath: "/usr/bin/openshift-controller-manager-tests-ext.gz",
	},
	{
		imageTag:   "operator-lifecycle-manager",
		binaryPath: "/usr/bin/olmv0-tests-ext.gz",
	},
	{
		imageTag:   "ovn-kubernetes",
		binaryPath: "/usr/bin/ovn-kubernetes-tests-ext.gz",
	},
	{
		imageTag:   "haproxy-router",
		binaryPath: "/usr/bin/router-tests-ext.gz",
	},
	{
		imageTag:   "service-ca-operator",
		binaryPath: "/usr/bin/service-ca-operator-tests-ext.gz",
	},
	{
		imageTag:      "vsphere-csi-driver-operator",
		binaryPath:    "/usr/bin/vmware-vsphere-csi-driver-operator-tests-ext.gz",
		architectures: []string{"amd64"},
	},
}

// extractJSON finds the first JSON object or array in output, skipping any non-JSON log lines
// that precede it. This is necessary because some extension binaries output warnings or debug
// logging to stdout before the JSON payload.
func extractJSON(output []byte) ([]byte, error) {
	jsonBegins := -1
	lines := bytes.Split(output, []byte("\n"))
	for i, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			jsonBegins = 0
			for j := 0; j < i; j++ {
				jsonBegins += len(lines[j]) + 1 // +1 for the newline character
			}
			jsonBegins += len(line) - len(trimmed) // Add any leading whitespace
			break
		}
	}

	if jsonBegins == -1 {
		return nil, fmt.Errorf("no valid JSON found in output: %s", string(output))
	}

	var raw json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(output[jsonBegins:]))
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("no valid JSON found in output: %w", err)
	}
	return raw, nil
}

// Info returns information about this particular extension.
func (b *TestBinary) Info(ctx context.Context) (*Extension, error) {
	if b.info != nil {
		return b.info, nil
	}

	start := time.Now()
	binName := filepath.Base(b.binaryPath)

	logrus.Infof("Fetching info for %s", binName)
	command := exec.Command(b.binaryPath, "info")
	infoJson, err := runWithTimeout(ctx, command, 10*time.Minute)
	if err != nil {
		logrus.Errorf("Failed to fetch info for %s: %v", binName, err)
		logrus.Errorf("Command output for %s: %s", binName, string(infoJson))
		return nil, fmt.Errorf("failed running '%s info': %w\nOutput: %s", b.binaryPath, err, infoJson)
	}
	jsonData, err := extractJSON(infoJson)
	if err != nil {
		logrus.Errorf("No valid JSON found in output from %s info command", binName)
		logrus.Errorf("Raw output from %s: %s", binName, string(infoJson))
		return nil, fmt.Errorf("no valid JSON found in output from '%s info' command", binName)
	}
	var info Extension
	err = json.Unmarshal(jsonData, &info)
	if err != nil {
		logrus.Errorf("Failed to unmarshal JSON from %s: %v", binName, err)
		logrus.Errorf("JSON data from %s: %s", binName, string(jsonData))
		return nil, errors.Wrapf(err, "couldn't unmarshal extension info from %s: %s", binName, string(jsonData))
	}
	b.info = &info

	// Set fields origin knows or calculates:
	b.info.Binary = b
	b.info.Source.SourceBinary = binName
	b.info.Source.SourceImage = b.imageTag
	b.info.ExtensionArtifactDir = path.Join(os.Getenv("ARTIFACT_DIR"), safeComponentPath(&b.info.Component))

	logrus.Infof("Fetched info for %s in %v", binName, time.Since(start))
	return b.info, nil
}

// ListTests takes a list of EnvironmentFlags to pass to the command so it can determine for itself which tests are relevant.
// returns which tests this binary advertises.
func (b *TestBinary) ListTests(ctx context.Context, envFlags EnvironmentFlags) (ExtensionTestSpecs, error) {
	var tests ExtensionTestSpecs
	start := time.Now()
	binName := filepath.Base(b.binaryPath)

	binLogger := logrus.WithField("binary", binName)
	binLogger.Info("Listing tests")
	binLogger.Infof("OTE API version is: %s", b.info.APIVersion)
	envFlags = b.filterToApplicableEnvironmentFlags(envFlags)
	command := exec.Command(b.binaryPath, "list", "-o", "jsonl")
	binLogger.Infof("Adding the following applicable flags to the list command: %s", envFlags.String())
	command.Args = append(command.Args, envFlags.ArgStrings()...)
	testList, err := runWithTimeout(ctx, command, 10*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("failed running '%s list': %w\nOutput: %s", b.binaryPath, err, testList)
	}
	buf := bytes.NewBuffer(testList)
	for {
		line, err := buf.ReadString('\n')
		if err == io.EOF {
			break
		}
		if !strings.HasPrefix(line, "{") {
			continue
		}

		extensionTestSpec := new(ExtensionTestSpec)
		err = json.Unmarshal([]byte(line), extensionTestSpec)
		if err != nil {
			return nil, errors.Wrapf(err, "line: %s", line)
		}
		extensionTestSpec.Binary = b
		tests = append(tests, extensionTestSpec)
	}
	binLogger.Infof("Listed %d tests in %v", len(tests), time.Since(start))
	return tests, nil
}

// RunTests executes the named tests and returns the results.
func (b *TestBinary) RunTests(ctx context.Context, timeout time.Duration, env []string,
	names ...string) []*ExtensionTestResult {
	members := make(extensiontests.ExtensionTestSpecs, len(names))
	for i, name := range names {
		members[i] = &extensiontests.ExtensionTestSpec{Name: name}
	}
	return b.RunTestSpecs(ctx, timeout, env, members)
}

// RunTestSpecs runs the members in one child and returns one result per member, in member order,
// followed by failures for any results the child reported under names nobody requested. A planned
// multi-member group is dispatched with --require-group; other lists of names keep the legacy
// invocation. The listed lifecycles are kept on the results.
func (b *TestBinary) RunTestSpecs(ctx context.Context, timeout time.Duration, env []string, members extensiontests.ExtensionTestSpecs) []*ExtensionTestResult {
	if len(members) == 0 {
		return nil
	}
	names := members.Names()
	var results []*ExtensionTestResult
	binName := filepath.Base(b.binaryPath)

	// Configure EXTENSION_ARTIFACTS_DIR -- extension is responsible for MkdirAll if they want
	// to produce artifacts.
	if len(env) == 0 {
		env = os.Environ()
	}
	info, err := b.Info(ctx)
	if err != nil {
		logrus.Warningf("Failed to fetch info for %s: %v", binName, err)
		info = &Extension{}
	}
	env = append(env, fmt.Sprintf("EXTENSION_ARTIFACT_DIR=%s", info.ExtensionArtifactDir))

	// Build command
	args := []string{"run-test"}
	isGroup := len(names) > 1 && members[0].Group != nil
	if isGroup {
		// A dispatched group: the child validates that all names are members of one group.
		args = append(args, "--require-group")
		if timeout > 0 {
			args = append(args, "--timeout="+timeout.String())
		}
	}
	for _, name := range names {
		args = append(args, "-n", name)
	}
	args = append(args, "-o", "jsonl")
	command := exec.Command(b.binaryPath, args...)
	command.Env = env
	if isGroup {
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		start := time.Now().UTC()
		cmdErr := runCommandWithTimeout(ctx, command, timeout)
		for _, r := range extensiontests.DecodeGroupResults(members, stdout.Bytes(), stderr.Bytes(), cmdErr, start, time.Now().UTC()) {
			results = append(results, &ExtensionTestResult{r, info.Source})
		}
		return results
	}
	start := time.Now().UTC()
	testResult, cmdErr := runWithTimeout(ctx, command, timeout)
	end := time.Now().UTC()

	// Parse results backwards from the end of output. Test results are JSONL lines at the end
	// of the output, and we stop when we encounter a non-result line. This avoids parsing
	// stray JSON output (like etcd client logs) that may appear earlier in the output.
	expectedTests := make(map[string]*extensiontests.ExtensionTestSpec, len(members))
	for _, member := range members {
		expectedTests[member.Name] = member
	}
	lines := strings.Split(string(testResult), "\n")
	foundResults := false
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !strings.HasPrefix(line, "{") {
			// If we've already found results and hit a non-JSON line, stop parsing
			if foundResults {
				break
			}
			continue
		}
		result := &ExtensionTestResult{ExtensionTestResult: &extensiontests.ExtensionTestResult{}}
		err := json.Unmarshal([]byte(line), result)
		if err != nil {
			// If we've already found results and hit an unparseable line, stop parsing
			if foundResults {
				break
			}
			continue
		}
		// Validate this looks like a real test result (has required fields)
		// This filters out stray JSON like etcd client logs that have different fields
		if result.Name == "" || result.Result == "" {
			if foundResults {
				break
			}
			logrus.Warnf("Ignoring JSON line missing required fields (name/result): %s", truncateLine(line, 200))
			continue
		}
		foundResults = true

		// expectedTests starts with the list of test names we expect, and as we see them, we
		// remove them from the set. If we encounter a test result that's not in expectedTests,
		// then it means either:
		//  - we already saw a result for this test, which breaks the invariant that run-test
		//    returns one result for each test
		//  - we got a test result we didn't expect at all (maybe the external binary improperly
		//    mutated the name, or otherwise did something weird)
		if member, ok := expectedTests[result.Name]; !ok {
			result.Result = extensiontests.ResultFailed
			result.Error = fmt.Sprintf("test binary %q returned unexpected result: %s", binName, result.Name)
		} else if member.Lifecycle != "" {
			result.Lifecycle = member.Lifecycle
		}
		delete(expectedTests, result.Name)

		if len(members) == 1 && cmdErr != nil && result.Result != extensiontests.ResultFailed {
			result.Error = fmt.Sprintf("test binary %q reported %q but exited unsuccessfully: %v", binName, result.Result, cmdErr)
			result.Output = string(testResult)
			result.Result = extensiontests.ResultFailed
		}
		if result.StartTime == nil {
			result.StartTime = dbtime.Ptr(start)
		}
		if result.EndTime == nil {
			result.EndTime = dbtime.Ptr(end)
		}

		result.Source = info.Source
		results = append(results, result)
	}

	// If we end up with anything left in expected tests, generate failures for them because
	// we didn't get results for them.
	for _, member := range expectedTests {
		output := string(testResult)
		errorMsg := missingResultMessage(output)
		if cmdErr != nil {
			errorMsg += fmt.Sprintf("\nCommand error: %v", cmdErr)
		}
		results = append(results, &ExtensionTestResult{
			&extensiontests.ExtensionTestResult{
				Name:      member.Name,
				Lifecycle: member.Lifecycle,
				Result:    extensiontests.ResultFailed,
				StartTime: dbtime.Ptr(start),
				EndTime:   dbtime.Ptr(end),
				Duration:  end.Sub(start).Milliseconds(),
				Output:    output,
				Error:     errorMsg,
			},
			info.Source,
		})
	}
	return inMemberOrder(members, results)
}

// inMemberOrder returns one slot per member, holding its result or nil, followed by the results that
// match no member.
func inMemberOrder(members extensiontests.ExtensionTestSpecs, results []*ExtensionTestResult) []*ExtensionTestResult {
	ordered := make([]*ExtensionTestResult, len(members))
	used := make([]bool, len(results))
	for m, member := range members {
		for i, result := range results {
			if !used[i] && result.Name == member.Name {
				ordered[m] = result
				used[i] = true
				break
			}
		}
	}
	for i, result := range results {
		if !used[i] {
			ordered = append(ordered, result)
		}
	}
	return ordered
}

// missingResultMessage explains why a test has no result, using the child's output.
func missingResultMessage(output string) string {
	// Check if this was a framework initialization failure - provide a clearer error message
	errorMsg := "external binary did not produce a result for this test"
	if idx := strings.Index(output, "FRAMEWORK INITIALIZATION FAILED:"); idx >= 0 {
		// Find the end of the line containing the error
		endIdx := strings.Index(output[idx:], "\n")
		if endIdx > 0 {
			errorMsg = output[idx : idx+endIdx]
		} else {
			errorMsg = output[idx:]
		}
	}
	return errorMsg
}

func (b *TestBinary) ListImages(ctx context.Context) ([]extension.Image, error) {
	start := time.Now()
	binName := filepath.Base(b.binaryPath)

	logrus.Infof("Listing images for %q", binName)
	command := exec.Command(b.binaryPath, "images")
	output, err := runWithTimeout(ctx, command, 10*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("failed running '%s images': %w\nOutput: %s", b.binaryPath, err, output)
	}

	jsonData, err := extractJSON(output)
	if err != nil {
		// Extensions that have no images may output "null" instead of an array
		if bytes.Contains(output, []byte("null")) {
			logrus.Infof("Extension %q reported null images, treating as empty", binName)
			return []extension.Image{}, nil
		}
		logrus.Errorf("No valid JSON found in output from %s images command", binName)
		logrus.Errorf("Raw output from %s: %s", binName, string(output))
		return nil, fmt.Errorf("no valid JSON found in output from '%s images' command", binName)
	}

	var images []extension.Image
	err = json.Unmarshal(jsonData, &images)
	if err != nil {
		logrus.Errorf("Failed to unmarshal JSON from %s: %v", binName, err)
		logrus.Errorf("JSON data from %s: %s", binName, string(jsonData))
		return nil, errors.Wrapf(err, "couldn't unmarshal extension images from %s: %s", binName, string(jsonData))
	}

	logrus.Infof("Listed %d test images for %q in %v", len(images), binName, time.Since(start))
	return images, nil
}

// ExtractAllTestBinaries determines the optimal release payload to use, and extracts all the external
// test binaries from it (payload + permitted non-payload), and returns cleanup, binaries, and any
// unpermitted non-payload extensions for synthetic skip tests.
//
// localBinaryPaths is a list of extension binaries on the local filesystem to load directly.
// If localOnly is true, only local binaries are loaded (payload extraction is skipped).
func ExtractAllTestBinaries(ctx context.Context, parallelism int, localBinaryPaths []string, localOnly bool) (func(), TestBinaries, []UnpermittedExtension, error) {
	if len(os.Getenv("OPENSHIFT_SKIP_EXTERNAL_TESTS")) > 0 {
		logrus.Warning("Using built-in tests only due to OPENSHIFT_SKIP_EXTERNAL_TESTS being set")
		var internalBinaries []*TestBinary
		for _, b := range extensionBinaries {
			if b.binaryPath == os.Args[0] {
				internalBinaries = append(internalBinaries, &b)
			}
		}

		return func() {}, internalBinaries, nil, nil
	}

	if parallelism < 1 {
		return nil, nil, nil, errors.New("parallelism must be greater than zero")
	}

	// Load local extension binaries if provided (before payload extraction)
	var localBinaries []*TestBinary
	var localTempFiles []string // Track temp files for cleanup
	cleanupLocalFiles := func() {
		for _, tempFile := range localTempFiles {
			if err := os.Remove(tempFile); err != nil {
				logrus.Warnf("Failed to remove local temp file %s: %v", tempFile, err)
			}
		}
	}

	if len(localBinaryPaths) > 0 {
		hasValidPath := false

		for _, path := range localBinaryPaths {
			path = strings.TrimSpace(path)
			if path == "" {
				continue
			}
			hasValidPath = true

			logrus.Infof("Loading local extension binary from %s", path)

			// Check if file exists and is a regular file
			info, err := os.Stat(path)
			if err != nil {
				cleanupLocalFiles()
				return nil, nil, nil, fmt.Errorf("local extension binary not found: %s: %w", path, err)
			}
			if !info.Mode().IsRegular() {
				cleanupLocalFiles()
				return nil, nil, nil, fmt.Errorf("local extension binary is not a regular file: %s (mode: %v)", path, info.Mode())
			}

			// Create temp file for the binary (preserves source file for both .gz and non-.gz)
			tempFile, err := os.CreateTemp("", "local-ext-*.bin")
			if err != nil {
				cleanupLocalFiles()
				return nil, nil, nil, fmt.Errorf("failed to create temp file for %s: %w", path, err)
			}
			tempPath := tempFile.Name()
			if err := tempFile.Close(); err != nil {
				cleanupLocalFiles()
				if removeErr := os.Remove(tempPath); removeErr != nil {
					return nil, nil, nil, fmt.Errorf("failed to close temp file %s: %w (also failed to remove: %v)", tempPath, err, removeErr)
				}
				return nil, nil, nil, fmt.Errorf("failed to close temp file %s: %w", tempPath, err)
			}

			// Prepare the binary in temp (decompress .gz or copy non-.gz)
			if strings.HasSuffix(path, ".gz") {
				// Decompress to temp path
				if err := decompressGzipToFile(path, tempPath); err != nil {
					cleanupLocalFiles()
					if removeErr := os.Remove(tempPath); removeErr != nil {
						logrus.Warnf("Failed to remove temp file %s after decompression error: %v", tempPath, removeErr)
					}
					return nil, nil, nil, fmt.Errorf("failed to decompress %s: %w", path, err)
				}
			} else {
				// Copy non-.gz file to temp (preserves source file permissions)
				if err := copyFile(path, tempPath); err != nil {
					cleanupLocalFiles()
					if removeErr := os.Remove(tempPath); removeErr != nil {
						logrus.Warnf("Failed to remove temp file %s after copy error: %v", tempPath, removeErr)
					}
					return nil, nil, nil, fmt.Errorf("failed to copy %s to temp: %w", path, err)
				}
			}

			// Make executable (on temp copy, not source)
			if err := os.Chmod(tempPath, 0755); err != nil {
				cleanupLocalFiles()
				if removeErr := os.Remove(tempPath); removeErr != nil {
					logrus.Warnf("Failed to remove temp file %s after chmod error: %v", tempPath, removeErr)
				}
				return nil, nil, nil, fmt.Errorf("failed making temp binary %s executable: %w", tempPath, err)
			}

			localTempFiles = append(localTempFiles, tempPath)

			// Create TestBinary for temp path
			tb := &TestBinary{
				imageTag:   "local",
				binaryPath: tempPath,
			}

			localBinaries = append(localBinaries, tb)
		}

		// Validate non-empty input produced at least one valid path
		if !hasValidPath {
			cleanupLocalFiles()
			return nil, nil, nil, fmt.Errorf("--extension-binaries specified but no valid paths found (input was %v)", localBinaryPaths)
		}

		logrus.Infof("Loaded %d local extension binaries", len(localBinaries))
	}

	// Check for local-only mode (skip payload extraction)
	if localOnly {
		if len(localBinaries) == 0 {
			cleanupLocalFiles()
			return nil, nil, nil, fmt.Errorf("--extension-binaries-only set but no local binaries loaded")
		}
		logrus.Info("Local-only mode: skipping payload extraction (--extension-binaries-only set)")
		return cleanupLocalFiles, localBinaries, nil, nil
	}

	// Filter extension binaries based on environment variables
	filteredBinaries := filterExtensionBinariesByTags(extensionBinaries)
	filteredBinaries = filterExtensionBinariesByArchitecture(filteredBinaries, extensionBinaryArchitecture(runtime.GOARCH))

	releaseImage, err := DetermineReleasePayloadImage()
	if err != nil {
		cleanupLocalFiles()
		return nil, nil, nil, errors.WithMessage(err, "couldn't determine release image")
	}

	tmpDir, err := os.MkdirTemp("", "external-binary")
	if err != nil {
		cleanupLocalFiles()
		return nil, nil, nil, fmt.Errorf("failed to create temporary directory: %w", err)
	}

	defer os.RemoveAll(tmpDir)

	oc := exutil.NewCLIWithoutNamespace("default")
	registryAuthFilePath, err := DetermineRegistryAuthFilePath(tmpDir, oc)
	if err != nil {
		cleanupLocalFiles()
		return nil, nil, nil, fmt.Errorf("failed to determine registry auth file path: %w", err)
	}

	externalBinaryProvider, err := NewExternalBinaryProvider(releaseImage, registryAuthFilePath)
	if err != nil {
		cleanupLocalFiles()
		return nil, nil, nil, errors.WithMessage(err, "could not create external binary provider")
	}

	permitPatterns, err := DiscoverNonPayloadBinaryAdmission(ctx, oc.AdminConfig())
	if err != nil {
		logrus.Warnf("Skipping non-payload extension discovery (admission check failed): %v", err)
		permitPatterns = nil
	}
	permittedNonPayload, unpermittedNonPayload, err := discoverNonPayloadExtensions(ctx, oc, permitPatterns)
	if err != nil {
		logrus.Warnf("Non-payload extension discovery failed: %v", err)
	}

	var (
		binaries []*TestBinary
		mu       sync.Mutex
		wg       sync.WaitGroup
		errCh    = make(chan error, len(filteredBinaries))
		jobCh    = make(chan TestBinary)
	)

	// Producer: sends jobs to the jobCh channel
	go func() {
		defer close(jobCh)
		for _, b := range filteredBinaries {
			select {
			case <-ctx.Done():
				return // Exit if context is cancelled
			case jobCh <- b:
			}
		}
	}()

	// Consumer workers: extract test binaries concurrently
	for i := 0; i < parallelism; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return // Context is cancelled
				case b, ok := <-jobCh:
					if !ok {
						return // Channel is closed
					}

					// Self reference, no need to extract
					if b.binaryPath == os.Args[0] {
						mu.Lock()
						binaries = append(binaries, &b)
						mu.Unlock()
						continue
					}

					testBinary, err := externalBinaryProvider.ExtractBinaryFromReleaseImage(b.imageTag, b.binaryPath)
					if err != nil {
						errCh <- err
						continue
					}
					mu.Lock()
					binaries = append(binaries, testBinary)
					mu.Unlock()
				}
			}

		}()
	}

	// Wait for all workers to finish
	wg.Wait()
	close(errCh)

	// Check if any errors were reported
	var errs []string
	for err := range errCh {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		cleanupLocalFiles()
		externalBinaryProvider.Cleanup()
		return nil, nil, nil, fmt.Errorf("encountered errors while extracting binaries: %s", strings.Join(errs, ";"))
	}

	for _, src := range permittedNonPayload {
		tb, err := externalBinaryProvider.ExtractBinaryFromImage(src.ImageRef, src.BinaryPath, src.imageTag())
		if err != nil {
			logrus.Warnf("Failed to extract non-payload extension from %s: %v", src.imageTag(), err)
			continue
		}
		binaries = append(binaries, tb)
	}

	// Append local binaries to payload binaries (additive mode)
	binaries = append(binaries, localBinaries...)

	// Combine cleanup functions (local temp files + payload cleanup)
	combinedCleanup := func() {
		cleanupLocalFiles()
		if externalBinaryProvider != nil {
			externalBinaryProvider.Cleanup()
		}
	}

	return combinedCleanup, binaries, unpermittedNonPayload, nil
}

type TestBinaries []*TestBinary

// Info fetches the info from all TestBinaries using the specified parallelism.
func (binaries TestBinaries) Info(ctx context.Context, parallelism int) ([]*Extension, error) {
	var (
		infos []*Extension
		mu    sync.Mutex
		wg    sync.WaitGroup
		errCh = make(chan error, len(binaries))
		jobCh = make(chan *TestBinary)
	)

	// Producer: sends jobs to the jobCh channel
	go func() {
		defer close(jobCh)
		for _, binary := range binaries {
			select {
			case <-ctx.Done():
				return // Exit when context is cancelled
			case jobCh <- binary:
			}
		}
	}()

	// Consumer workers: extract tests concurrently
	for i := 0; i < parallelism; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return // Exit when context is cancelled
				case binary, ok := <-jobCh:
					if !ok {
						return // Channel was closed
					}
					info, err := binary.Info(ctx)
					if err != nil {
						binName := filepath.Base(binary.binaryPath)
						logrus.Errorf("Failed to get info from binary %s: %v", binName, err)
						errCh <- fmt.Errorf("binary %s: %w", binName, err)
					}
					mu.Lock()
					infos = append(infos, info)
					mu.Unlock()
				}
			}
		}()
	}

	// Wait for all workers to finish
	wg.Wait()
	close(errCh)

	// Check if any errors were reported
	var errs []string
	for err := range errCh {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		logrus.Errorf("Failed to fetch info from %d binaries", len(errs))
		return nil, fmt.Errorf("encountered errors while fetching info: %s", strings.Join(errs, "; "))
	}

	return infos, nil
}

func (binaries TestBinaries) ListImages(ctx context.Context, parallelism int) ([]extension.Image, error) {
	var (
		allImages []extension.Image
		mu        sync.Mutex
		wg        sync.WaitGroup
		errCh     = make(chan error, len(binaries))
		jobCh     = make(chan *TestBinary)
	)

	// Producer: sends jobs to the jobCh channel
	go func() {
		defer close(jobCh)
		for _, binary := range binaries {
			select {
			case <-ctx.Done():
				return // Exit when context is cancelled
			case jobCh <- binary:
			}
		}
	}()

	// Consumer workers: extract tests concurrently
	for i := 0; i < parallelism; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return // Exit when context is cancelled
				case binary, ok := <-jobCh:
					if !ok {
						return // Channel was closed
					}
					if binary.binaryPath == os.Args[0] {
						continue // Skip self - only external binaries need to be queried for images
					}

					images, err := binary.ListImages(ctx)
					if err != nil {
						errCh <- err
					}
					mu.Lock()
					allImages = append(allImages, images...)
					mu.Unlock()
				}
			}
		}()
	}

	// Wait for all workers to finish
	wg.Wait()
	close(errCh)

	// Check if any errors were reported
	var errs []string
	for err := range errCh {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("encountered errors while listing tests: %s", strings.Join(errs, ";"))
	}

	return allImages, nil
}

// ListTests extracts the tests from all TestBinaries using the specified parallelism,
// and passes the provided EnvironmentFlags for proper filtering of results.
func (binaries TestBinaries) ListTests(ctx context.Context, parallelism int, envFlags EnvironmentFlags) (ExtensionTestSpecs, error) {
	var (
		allTests ExtensionTestSpecs
		mu       sync.Mutex
		wg       sync.WaitGroup
		errCh    = make(chan error, len(binaries))
		jobCh    = make(chan *TestBinary)
	)

	// Producer: sends jobs to the jobCh channel
	go func() {
		defer close(jobCh)
		for _, binary := range binaries {
			select {
			case <-ctx.Done():
				return // Exit when context is cancelled
			case jobCh <- binary:
			}
		}
	}()

	// Consumer workers: extract tests concurrently
	for i := 0; i < parallelism; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return // Exit when context is cancelled
				case binary, ok := <-jobCh:
					if !ok {
						return // Channel was closed
					}
					tests, err := binary.ListTests(ctx, envFlags)
					if err != nil {
						errCh <- err
					}
					mu.Lock()
					allTests = append(allTests, tests...)
					mu.Unlock()
				}
			}
		}()
	}

	// Wait for all workers to finish
	wg.Wait()
	close(errCh)

	// Check if any errors were reported
	var errs []string
	for err := range errCh {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("encountered errors while listing tests: %s", strings.Join(errs, ";"))
	}

	allTests, err := filterDiscoveredSpecsByROSA(allTests, envFlags)
	if err != nil {
		return nil, fmt.Errorf("failed applying ROSA exclusions to discovered tests: %w", err)
	}

	return allTests, nil
}

func runWithTimeout(ctx context.Context, c *exec.Cmd, timeout time.Duration) ([]byte, error) {
	var output bytes.Buffer
	c.Stdout, c.Stderr = &output, &output
	err := runCommandWithTimeout(ctx, c, timeout)
	return output.Bytes(), err
}

func runCommandWithTimeout(ctx context.Context, c *exec.Cmd, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = c.Process.Signal(syscall.SIGINT)
	}
	select {
	case err := <-done:
		return stderrors.Join(ctx.Err(), err)
	case <-time.After(time.Minute):
		_ = c.Process.Signal(syscall.SIGABRT)
	}
	select {
	case err := <-done:
		return stderrors.Join(ctx.Err(), err)
	case <-time.After(time.Minute):
		_ = c.Process.Kill()
		return stderrors.Join(ctx.Err(), <-done)
	}
}

var safePathRegexp = regexp.MustCompile(`[<>:"/\\|?*\s]+`)

// safeComponentPath sanitizes a component identifier to be safe for use as a file or directory name.
func safeComponentPath(c *extension.Component) string {
	return path.Join(
		safePathRegexp.ReplaceAllString(c.Product, "_"),
		safePathRegexp.ReplaceAllString(c.Kind, "_"),
		safePathRegexp.ReplaceAllString(c.Name, "_"),
	)
}

// filterExtensionBinariesByTags filters the extension binaries based on environment variables:
// - EXTENSION_BINARY_OVERRIDE_EXCLUDE_TAGS: comma-separated list of image tags to exclude
// - EXTENSION_BINARY_OVERRIDE_INCLUDE_TAGS: comma-separated list of image tags to include (use only these)
func filterExtensionBinariesByTags(binaries []TestBinary) []TestBinary {
	excludeTags := os.Getenv("EXTENSION_BINARY_OVERRIDE_EXCLUDE_TAGS")
	includeTags := os.Getenv("EXTENSION_BINARY_OVERRIDE_INCLUDE_TAGS")

	// If neither environment variable is set, return all binaries
	if excludeTags == "" && includeTags == "" {
		return binaries
	}

	var filtered []TestBinary

	// Parse exclude tags
	var excludeSet sets.Set[string]
	if excludeTags != "" {
		excludeList := strings.Split(excludeTags, ",")
		excludeSet = sets.New[string]()
		for _, tag := range excludeList {
			tag = strings.TrimSpace(tag)
			if tag != "" {
				excludeSet.Insert(tag)
			}
		}
		logrus.Infof("Excluding extension binaries with image tags: %v", excludeSet.UnsortedList())
	}

	// Parse include tags
	var includeSet sets.Set[string]
	if includeTags != "" {
		includeList := strings.Split(includeTags, ",")
		includeSet = sets.New[string]()
		for _, tag := range includeList {
			tag = strings.TrimSpace(tag)
			if tag != "" {
				includeSet.Insert(tag)
			}
		}
		logrus.Infof("Including only extension binaries with image tags: %v", includeSet.UnsortedList())
	}

	// Filter binaries
	for _, binary := range binaries {
		imageTag := binary.imageTag

		// If include tags are specified, only include binaries with those tags
		if includeSet != nil {
			if includeSet.Has(imageTag) {
				filtered = append(filtered, binary)
				logrus.Infof("Including extension binary with image tag: %s", imageTag)
			} else {
				logrus.Infof("Excluding extension binary with image tag: %s (not in include list)", imageTag)
			}
			continue
		}

		// If exclude tags are specified, exclude binaries with those tags
		if excludeSet != nil && excludeSet.Has(imageTag) {
			logrus.Infof("Excluding extension binary with image tag: %s", imageTag)
			continue
		}

		// Include the binary
		filtered = append(filtered, binary)
	}

	logrus.Infof("Filtered extension binaries: %d out of %d binaries will be processed", len(filtered), len(binaries))
	return filtered
}

// filterExtensionBinariesByArchitecture returns binaries available on architecture. Binaries
// without an architecture allowlist are available on all architectures.
func filterExtensionBinariesByArchitecture(binaries []TestBinary, architecture string) []TestBinary {
	filtered := make([]TestBinary, 0, len(binaries))
	for _, binary := range binaries {
		if len(binary.architectures) == 0 {
			filtered = append(filtered, binary)
			continue
		}
		for _, supportedArchitecture := range binary.architectures {
			if architecture == supportedArchitecture {
				filtered = append(filtered, binary)
				break
			}
		}
	}
	return filtered
}

// extensionBinaryArchitecture returns the target architecture used to select payload extension
// binaries. Multi-architecture CI may run a cross-compiled openshift-tests binary, so OCP_ARCH
// takes precedence over the executable's architecture when it is available. Native and legacy
// invocations fall back to the supplied runtime architecture.
func extensionBinaryArchitecture(runtimeArchitecture string) string {
	if architecture := os.Getenv("OCP_ARCH"); len(architecture) > 0 {
		return architecture
	}
	return runtimeArchitecture
}

// filterToApplicableEnvironmentFlags filters the provided envFlags to only those that are applicable to the
// APIVersion of OTE within the external binary.
func (b *TestBinary) filterToApplicableEnvironmentFlags(envFlags EnvironmentFlags) EnvironmentFlags {
	apiVersion := b.info.APIVersion
	filtered := EnvironmentFlags{}
	for _, flag := range envFlags {
		if semver.Compare(apiVersion, flag.SinceVersion) >= 0 {
			filtered = append(filtered, flag)
		}
	}

	return filtered
}

func (s nonPayloadSource) imageTag() string {
	return fmt.Sprintf("%s/%s:%s", s.Namespace, s.ImageStream, s.Tag)
}

// discoverNonPayloadExtensions lists ImageStreamTags with ComponentAnnotation in all namespaces,
// parses binary annotation and image ref, and splits into permitted vs unpermitted by the admission result.
func discoverNonPayloadExtensions(ctx context.Context, oc *exutil.CLI, permitPatterns []PermitPattern) (permitted []nonPayloadSource, unpermitted []UnpermittedExtension, err error) {
	if len(permitPatterns) == 0 {
		return nil, nil, nil
	}
	imageClient := oc.AdminImageClient().ImageV1()
	// Search all namespaces
	list, err := imageClient.ImageStreamTags("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list ImageStreamTags in all namespaces: %v", err)
	}
	for i := range list.Items {
		ist := &list.Items[i]
		component := ist.Annotations[ComponentAnnotation]
		if component == "" {
			continue
		}
		binAnnot := ist.Annotations[BinaryAnnotation]
		if binAnnot == "" {
			continue
		}
		binPath, binArgs := parseBinaryAnnotation(binAnnot)
		if binPath == "" {
			continue
		}
		imageRef := ist.Image.DockerImageReference
		namespace := ist.Namespace
		if imageRef == "" {
			logrus.Warnf("ImageStreamTag %s/%s has no image reference", namespace, ist.Name)
			continue
		}
		streamName, tagName := splitImageStreamTagName(ist.Name)
		if streamName == "" || tagName == "" {
			continue
		}
		source := nonPayloadSource{
			Namespace:   namespace,
			ImageStream: streamName,
			Tag:         tagName,
			ImageRef:    imageRef,
			BinaryPath:  binPath,
			Component:   component,
			BinaryArgs:  binArgs,
		}
		if MatchesAnyPermit(namespace, streamName, permitPatterns) {
			permitted = append(permitted, source)
		} else {
			unpermitted = append(unpermitted, UnpermittedExtension{
				Namespace:   namespace,
				ImageStream: streamName,
				Tag:         tagName,
				Component:   component,
			})
		}
	}

	return permitted, unpermitted, nil
}

func parseBinaryAnnotation(v string) (path, args string) {
	v = strings.TrimSpace(v)
	idx := strings.Index(v, " ")
	if idx < 0 {
		return v, ""
	}
	return strings.TrimSpace(v[:idx]), strings.TrimSpace(v[idx+1:])
}

func splitImageStreamTagName(name string) (stream, tag string) {
	idx := strings.LastIndex(name, ":")
	if idx < 0 {
		return "", ""
	}
	return name[:idx], name[idx+1:]
}

// truncateLine truncates a string to maxLen characters, adding "..." if truncated.
func truncateLine(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
