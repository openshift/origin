package extensions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/sirupsen/logrus"

	"github.com/openshift/origin/pkg/clioptions/clusterdiscovery"
)

// registryDummyKubeconfig carries no credentials and points at a port nothing listens on. Some
// binaries refuse to list, or silently register fewer tests, without a kubeconfig; this satisfies
// them without letting any binary tailor its list to the cluster under test.
const registryDummyKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: ote-registry
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: ote-registry
  context:
    cluster: ote-registry
    user: ote-registry
current-context: ote-registry
users:
- name: ote-registry
  user: {}
`

// registryStrippedEnv are removed from the environment when listing the registry, so the list depends
// only on the payload. Some binaries list fewer tests when they can reach a cluster, and the in-cluster
// variables would point a client at the CI build cluster. CSI jobs supply driver manifests that origin
// turns into extra "External Storage" tests for that driver.
var registryStrippedEnv = []string{
	"KUBECONFIG", "KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT",
	clusterdiscovery.CSIManifestEnvVar, clusterdiscovery.OCPManifestEnvVar,
}

// registryListTimeout bounds each list attempt. The process is killed when it expires, because this
// runs before any tests and a hung binary must not stall the job.
var registryListTimeout = 5 * time.Minute

// Values of RegisteredBinary.ListedWith, recording which listing a test appeared in.
const (
	ListedWithBoth            = "both"
	ListedWithNoKubeconfig    = "no-kubeconfig"
	ListedWithDummyKubeconfig = "dummy-kubeconfig"
)

// RegisteredBinary is the full list of tests one extension binary registers, independent of the
// environment openshift-tests is running in.
type RegisteredBinary struct {
	ImageTag      string
	BinaryPath    string
	ImagePullSpec string
	ImageDigest   string
	ReleaseImage  string
	Info          *Extension
	// Specs is the union of the listings with no kubeconfig and with registryDummyKubeconfig.
	Specs ExtensionTestSpecs
	// ListedWith records, for each spec, which listing it appeared in.
	ListedWith               map[*ExtensionTestSpec]string
	NoKubeconfigTestCount    int
	DummyKubeconfigTestCount int
	NoKubeconfigErr          error
	DummyKubeconfigErr       error
	// Err is set when the binary could not be listed at all.
	Err error
}

// ListRegisteredTests lists every test each binary registers. Every binary is listed twice with no
// environment flags, once with no kubeconfig and once with a credential-free dummy kubeconfig, and
// the union is kept: some binaries register more without a cluster, others only with a kubeconfig.
// Failures are recorded per binary rather than returned, so one broken binary doesn't hide the rest
// of the registry, and every binary gets a result even if the context ends first.
func (binaries TestBinaries) ListRegisteredTests(ctx context.Context, parallelism int) []*RegisteredBinary {
	results := make([]*RegisteredBinary, len(binaries))
	for i, binary := range binaries {
		results[i] = &RegisteredBinary{
			ImageTag:      binary.imageTag,
			BinaryPath:    binary.SourceBinaryPath(),
			ImagePullSpec: binary.imagePullSpec,
			ImageDigest:   ImageDigest(binary.imagePullSpec),
			ReleaseImage:  binary.releaseImage,
		}
	}

	kubeconfig, cleanup, kubeconfigErr := writeRegistryDummyKubeconfig()
	defer cleanup()
	if kubeconfigErr != nil {
		logrus.WithError(kubeconfigErr).Warn("Unable to write the dummy kubeconfig, listing registered tests without one only")
	}

	var (
		wg    sync.WaitGroup
		jobCh = make(chan int)
	)
	go func() {
		defer close(jobCh)
		for i := range binaries {
			select {
			case <-ctx.Done():
				return
			case jobCh <- i:
			}
		}
	}()
	for w := 0; w < parallelism; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobCh {
				if ctx.Err() != nil {
					continue
				}
				binaries[i].listRegistered(ctx, results[i], kubeconfig, kubeconfigErr)
			}
		}()
	}
	wg.Wait()

	for i, result := range results {
		if result.Info == nil && result.Err == nil {
			result.Err = fmt.Errorf("not listed before the registry deadline: %w", ctx.Err())
		}
		if result.Err != nil {
			logrus.WithError(result.Err).WithField("binary", filepath.Base(binaries[i].binaryPath)).Warn("Failed to list registered tests")
		}
	}

	sort.SliceStable(results, func(i, j int) bool {
		if results[i].ImageTag != results[j].ImageTag {
			return results[i].ImageTag < results[j].ImageTag
		}
		return results[i].BinaryPath < results[j].BinaryPath
	})
	return results
}

func writeRegistryDummyKubeconfig() (string, func(), error) {
	dir, err := os.MkdirTemp("", "ote-registry")
	if err != nil {
		return "", func() {}, err
	}
	cleanup := func() {
		if err := os.RemoveAll(dir); err != nil {
			logrus.WithError(err).Warnf("Failed to remove dummy kubeconfig dir %s", dir)
		}
	}
	path := filepath.Join(dir, "kubeconfig")
	if err := os.WriteFile(path, []byte(registryDummyKubeconfig), 0600); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return path, cleanup, nil
}

// listRegistered fills result with this binary's info and the union of both listings.
func (b *TestBinary) listRegistered(ctx context.Context, result *RegisteredBinary, kubeconfig string, kubeconfigErr error) {
	binLogger := logrus.WithField("binary", filepath.Base(b.binaryPath))
	start := time.Now()

	result.Info, result.Err = b.Info(ctx)
	if result.Err != nil {
		return
	}

	var noKubeconfigSpecs, dummySpecs ExtensionTestSpecs
	noKubeconfigSpecs, result.NoKubeconfigErr = b.listRegisteredOnce(ctx, "")
	switch {
	case kubeconfigErr != nil:
		result.DummyKubeconfigErr = fmt.Errorf("dummy kubeconfig unavailable: %w", kubeconfigErr)
	case ctx.Err() != nil:
		result.DummyKubeconfigErr = ctx.Err()
	default:
		dummySpecs, result.DummyKubeconfigErr = b.listRegisteredOnce(ctx, kubeconfig)
	}
	result.NoKubeconfigTestCount = len(noKubeconfigSpecs)
	result.DummyKubeconfigTestCount = len(dummySpecs)

	if result.NoKubeconfigErr != nil && result.DummyKubeconfigErr != nil {
		result.Err = errors.Join(
			fmt.Errorf("without a kubeconfig: %w", result.NoKubeconfigErr),
			fmt.Errorf("with a dummy kubeconfig: %w", result.DummyKubeconfigErr))
		return
	}
	result.Specs, result.ListedWith = unionRegisteredSpecs(noKubeconfigSpecs, dummySpecs)
	binLogger.Infof("Listed %d registered tests (%d without a kubeconfig, %d with a dummy kubeconfig) in %v",
		len(result.Specs), result.NoKubeconfigTestCount, result.DummyKubeconfigTestCount, time.Since(start))
}

// unionRegisteredSpecs merges two listings by test name. Names are counted, not just matched, so a
// binary that registers the same name twice keeps both.
func unionRegisteredSpecs(noKubeconfig, dummy ExtensionTestSpecs) (ExtensionTestSpecs, map[*ExtensionTestSpec]string) {
	specs := make(ExtensionTestSpecs, 0, max(len(noKubeconfig), len(dummy)))
	listedWith := make(map[*ExtensionTestSpec]string, cap(specs))

	dummyCounts := map[string]int{}
	for _, spec := range dummy {
		dummyCounts[spec.Name]++
	}
	noKubeconfigCounts := map[string]int{}
	for _, spec := range noKubeconfig {
		specs = append(specs, spec)
		listedWith[spec] = ListedWithNoKubeconfig
		if dummyCounts[spec.Name] > noKubeconfigCounts[spec.Name] {
			listedWith[spec] = ListedWithBoth
		}
		noKubeconfigCounts[spec.Name]++
	}
	for _, spec := range dummy {
		if noKubeconfigCounts[spec.Name] > 0 {
			noKubeconfigCounts[spec.Name]--
			continue
		}
		specs = append(specs, spec)
		listedWith[spec] = ListedWithDummyKubeconfig
	}
	return specs, listedWith
}

func (b *TestBinary) listRegisteredOnce(ctx context.Context, kubeconfig string) (ExtensionTestSpecs, error) {
	ctx, cancel := context.WithTimeout(ctx, registryListTimeout)
	defer cancel()
	output, err := registryListCommand(ctx, b.binaryPath, kubeconfig, os.Environ()).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("'%s list' failed: %w\nOutput: %s", filepath.Base(b.binaryPath), err, truncateLine(string(output), 2000))
	}
	specs, skipped := parseRegistryListOutput(output)
	if skipped > 0 {
		logrus.WithField("binary", filepath.Base(b.binaryPath)).Warnf("Skipped %d unparseable JSON lines while listing registered tests", skipped)
	}
	for _, spec := range specs {
		spec.Binary = b
	}
	return specs, nil
}

// registryListCommand builds the list invocation: no environment flags, and no kubeconfig unless one
// is given. The process is killed when ctx ends, and WaitDelay stops a lingering child that holds the
// output pipe from blocking the caller.
func registryListCommand(ctx context.Context, binaryPath, kubeconfig string, environ []string) *exec.Cmd {
	command := exec.CommandContext(ctx, binaryPath, "list", "-o", "jsonl")
	command.Env = registryListEnv(environ, kubeconfig)
	command.WaitDelay = 10 * time.Second
	return command
}

func registryListEnv(environ []string, kubeconfig string) []string {
	env := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		stripped := false
		for _, name := range registryStrippedEnv {
			if strings.HasPrefix(kv, name+"=") {
				stripped = true
				break
			}
		}
		if !stripped {
			env = append(env, kv)
		}
	}
	if kubeconfig != "" {
		env = append(env, "KUBECONFIG="+kubeconfig)
	}
	return env
}

// parseRegistryListOutput parses JSONL specs, ignoring lines that don't start with '{' (some binaries
// print logs and stack traces to stdout) and JSON objects that aren't specs. It returns the number of
// '{' lines it could not parse.
func parseRegistryListOutput(output []byte) (ExtensionTestSpecs, int) {
	var specs ExtensionTestSpecs
	skipped := 0
	for _, line := range bytes.Split(output, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("{")) {
			continue
		}
		spec := new(ExtensionTestSpec)
		if err := json.Unmarshal(line, spec); err != nil {
			skipped++
			continue
		}
		if spec.ExtensionTestSpec == nil || spec.Name == "" {
			continue
		}
		specs = append(specs, spec)
	}
	return specs, skipped
}

// ImageDigest returns the digest of a by-digest pull spec, or "" for tag references.
func ImageDigest(pullSpec string) string {
	if i := strings.LastIndex(pullSpec, "@"); i >= 0 {
		return pullSpec[i+1:]
	}
	return ""
}

// SuiteQualifiers is a suite's name and its CEL qualifiers, with any child suites' qualifiers already merged in.
type SuiteQualifiers struct {
	Name       string
	Qualifiers []string
}

// SuiteMembership returns the names of the suites each spec belongs to, using the same CEL variables
// as the upstream OTE qualifier filter. Each distinct qualifier is compiled once, which matters when
// evaluating every suite against thousands of specs. Suites without qualifiers match nothing, and a
// qualifier that fails to compile or evaluate is treated as not matching.
func SuiteMembership(specs ExtensionTestSpecs, suites []SuiteQualifiers) (map[*ExtensionTestSpec][]string, error) {
	env, err := cel.NewEnv(
		cel.Variable("source", cel.StringType),
		cel.Variable("name", cel.StringType),
		cel.Variable("originalName", cel.StringType),
		cel.Variable("labels", cel.ListType(cel.StringType)),
		cel.Variable("codeLocations", cel.ListType(cel.StringType)),
		cel.Variable("tags", cel.MapType(cel.StringType, cel.StringType)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create CEL environment: %w", err)
	}

	programs := map[string]cel.Program{}
	for _, suite := range suites {
		for _, q := range suite.Qualifiers {
			if _, ok := programs[q]; ok {
				continue
			}
			prg, err := compileQualifier(env, q)
			if err != nil {
				logrus.WithError(err).WithField("suite", suite.Name).Warn("Skipping suite qualifier that does not compile")
			}
			programs[q] = prg
		}
	}

	membership := make(map[*ExtensionTestSpec][]string, len(specs))
	evalErrors := 0
	for _, spec := range specs {
		vars := map[string]interface{}{
			"name":          spec.Name,
			"source":        spec.Source,
			"originalName":  spec.OriginalName,
			"labels":        spec.Labels.UnsortedList(),
			"codeLocations": spec.CodeLocations,
			"tags":          spec.Tags,
		}
		results := make(map[string]bool, len(programs))
		matches := func(q string) bool {
			if r, ok := results[q]; ok {
				return r
			}
			matched := false
			if prg := programs[q]; prg != nil {
				out, _, err := prg.Eval(vars)
				if err != nil {
					evalErrors++
				}
				matched = err == nil && out == types.True
			}
			results[q] = matched
			return matched
		}

		var names []string
		for _, suite := range suites {
			for _, q := range suite.Qualifiers {
				if matches(q) {
					names = append(names, suite.Name)
					break
				}
			}
		}
		sort.Strings(names)
		membership[spec] = names
	}
	if evalErrors > 0 {
		logrus.Warnf("%d suite qualifier evaluations failed and were treated as not matching", evalErrors)
	}
	return membership, nil
}

func compileQualifier(env *cel.Env, expr string) (cel.Program, error) {
	ast, iss := env.Compile(expr)
	if iss.Err() != nil {
		return nil, fmt.Errorf("error compiling CEL expression '%s': %w", expr, iss.Err())
	}
	return env.Program(ast)
}
