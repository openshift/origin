package extensions

import (
	"bytes"
	"context"
	"encoding/json"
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
)

// registryDummyKubeconfig is used when a binary refuses to list without a kubeconfig. It carries no
// credentials and points at a port nothing listens on, so a binary that does try to reach the cluster
// fails fast instead of tailoring its list to the cluster under test.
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

// registryStrippedEnv are removed from the environment when listing the registry. Some binaries list
// fewer tests when they can reach a cluster, and the in-cluster variables would point a client at the
// CI build cluster.
var registryStrippedEnv = []string{"KUBECONFIG", "KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT"}

// RegisteredBinary is the full list of tests one extension binary registers, independent of the
// environment openshift-tests is running in.
type RegisteredBinary struct {
	ImageTag      string
	BinaryPath    string
	ImagePullSpec string
	ImageDigest   string
	ReleaseImage  string
	Info          *Extension
	Specs         ExtensionTestSpecs
	// UsedDummyKubeconfig is set when listing only succeeded with registryDummyKubeconfig.
	UsedDummyKubeconfig bool
	Err                 error
}

// ListRegisteredTests lists every test each binary registers, without environment flags or a
// kubeconfig. Failures are recorded per binary rather than returned, so one broken binary doesn't
// hide the rest of the registry.
func (binaries TestBinaries) ListRegisteredTests(ctx context.Context, parallelism int) []*RegisteredBinary {
	var (
		results []*RegisteredBinary
		mu      sync.Mutex
		wg      sync.WaitGroup
		jobCh   = make(chan *TestBinary)
	)

	go func() {
		defer close(jobCh)
		for _, binary := range binaries {
			select {
			case <-ctx.Done():
				return
			case jobCh <- binary:
			}
		}
	}()

	for i := 0; i < parallelism; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for binary := range jobCh {
				result := &RegisteredBinary{
					ImageTag:      binary.imageTag,
					BinaryPath:    binary.SourceBinaryPath(),
					ImagePullSpec: binary.imagePullSpec,
					ImageDigest:   ImageDigest(binary.imagePullSpec),
					ReleaseImage:  binary.releaseImage,
				}
				result.Info, result.Err = binary.Info(ctx)
				if result.Err == nil {
					result.Specs, result.UsedDummyKubeconfig, result.Err = binary.ListRegisteredTests(ctx)
				}
				if result.Err != nil {
					logrus.WithError(result.Err).WithField("binary", filepath.Base(binary.binaryPath)).Warn("Failed to list registered tests")
				}
				mu.Lock()
				results = append(results, result)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool {
		if results[i].ImageTag != results[j].ImageTag {
			return results[i].ImageTag < results[j].ImageTag
		}
		return results[i].BinaryPath < results[j].BinaryPath
	})
	return results
}

// ListRegisteredTests lists every test this binary registers. It passes no environment flags, which
// makes OTE return every spec, and runs without a kubeconfig. If the binary fails that way, it retries
// once with a credential-free dummy kubeconfig. The returned bool reports whether the fallback was used.
func (b *TestBinary) ListRegisteredTests(ctx context.Context) (ExtensionTestSpecs, bool, error) {
	binName := filepath.Base(b.binaryPath)
	binLogger := logrus.WithField("binary", binName)
	start := time.Now()

	output, err := runWithTimeout(ctx, registryListCommand(b.binaryPath, "", os.Environ()), 10*time.Minute)
	if err == nil {
		specs := b.parseRegisteredTests(output)
		binLogger.Infof("Listed %d registered tests in %v", len(specs), time.Since(start))
		return specs, false, nil
	}
	binLogger.WithError(err).Warn("Listing registered tests without a kubeconfig failed, retrying with a dummy kubeconfig")

	dir, mkErr := os.MkdirTemp("", "ote-registry")
	if mkErr != nil {
		return nil, false, fmt.Errorf("failed creating dummy kubeconfig dir after '%s list' failed (%v): %w", binName, err, mkErr)
	}
	defer os.RemoveAll(dir)
	kubeconfig := filepath.Join(dir, "kubeconfig")
	if writeErr := os.WriteFile(kubeconfig, []byte(registryDummyKubeconfig), 0600); writeErr != nil {
		return nil, false, fmt.Errorf("failed writing dummy kubeconfig after '%s list' failed (%v): %w", binName, err, writeErr)
	}

	fallbackOutput, fallbackErr := runWithTimeout(ctx, registryListCommand(b.binaryPath, kubeconfig, os.Environ()), 10*time.Minute)
	if fallbackErr != nil {
		return nil, true, fmt.Errorf("'%s list' failed without a kubeconfig (%v) and with a dummy kubeconfig: %w\nOutput: %s",
			binName, err, fallbackErr, truncateLine(string(fallbackOutput), 2000))
	}
	specs := b.parseRegisteredTests(fallbackOutput)
	binLogger.Infof("Listed %d registered tests with a dummy kubeconfig in %v", len(specs), time.Since(start))
	return specs, true, nil
}

func (b *TestBinary) parseRegisteredTests(output []byte) ExtensionTestSpecs {
	specs, skipped := parseRegistryListOutput(output)
	if skipped > 0 {
		logrus.WithField("binary", filepath.Base(b.binaryPath)).Warnf("Skipped %d unparseable JSON lines while listing registered tests", skipped)
	}
	for _, spec := range specs {
		spec.Binary = b
	}
	return specs
}

// registryListCommand builds the list invocation: no environment flags, and no kubeconfig unless one is given.
func registryListCommand(binaryPath, kubeconfig string, environ []string) *exec.Cmd {
	command := exec.Command(binaryPath, "list", "-o", "jsonl")
	command.Env = registryListEnv(environ, kubeconfig)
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
