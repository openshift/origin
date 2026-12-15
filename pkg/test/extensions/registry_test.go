package extensions

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistryListCommand(t *testing.T) {
	environ := []string{
		"PATH=/usr/bin",
		"KUBECONFIG=/real/kubeconfig",
		"KUBERNETES_SERVICE_HOST=10.0.0.1",
		"KUBERNETES_SERVICE_PORT=443",
		"KUBECONFIG_EXTRA=kept",
		"ARTIFACT_DIR=/tmp/artifacts",
	}

	tests := []struct {
		name       string
		kubeconfig string
		wantEnv    []string
	}{
		{
			name:    "no kubeconfig",
			wantEnv: []string{"PATH=/usr/bin", "KUBECONFIG_EXTRA=kept", "ARTIFACT_DIR=/tmp/artifacts"},
		},
		{
			name:       "dummy kubeconfig",
			kubeconfig: "/tmp/dummy",
			wantEnv:    []string{"PATH=/usr/bin", "KUBECONFIG_EXTRA=kept", "ARTIFACT_DIR=/tmp/artifacts", "KUBECONFIG=/tmp/dummy"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := registryListCommand("/bin/ext", tt.kubeconfig, environ)
			assert.Equal(t, []string{"/bin/ext", "list", "-o", "jsonl"}, cmd.Args, "registry listing must not pass environment flags")
			assert.Equal(t, tt.wantEnv, cmd.Env)
		})
	}
}

func TestParseRegistryListOutput(t *testing.T) {
	output := strings.Join([]string{
		`I1215 10:00:00.000000 1 main.go:1] starting`,
		`{"name":"[sig-a] test one","labels":{"Serial":{}},"source":"openshift:payload:a","lifecycle":"blocking"}`,
		`goroutine 1 [running]:`,
		`  {"name":"indented lines are ignored like ListTests does"}`,
		`{"level":"info","msg":"a stray JSON log line"}`,
		`{"name": truncated`,
		`{"name":"[sig-a] test two","source":"openshift:payload:a"}`,
	}, "\n")

	specs, skipped := parseRegistryListOutput([]byte(output))
	require.Len(t, specs, 2)
	assert.Equal(t, 1, skipped)
	assert.Equal(t, "[sig-a] test one", specs[0].Name)
	assert.True(t, specs[0].Labels.Has("Serial"))
	assert.Equal(t, "[sig-a] test two", specs[1].Name, "the last line must be parsed even without a trailing newline")

	specs, skipped = parseRegistryListOutput([]byte("no tests here\n"))
	assert.Empty(t, specs)
	assert.Zero(t, skipped)
}

// writeFakeExtension writes a shell script that behaves like an OTE binary's list command.
func writeFakeExtension(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-tests-ext")
	script := "#!/bin/sh\n" +
		`if [ "$*" != "list -o jsonl" ]; then echo "unexpected args: $*" >&2; exit 3; fi` + "\n" +
		`if [ -n "$KUBERNETES_SERVICE_HOST" ]; then echo "in-cluster env leaked" >&2; exit 4; fi` + "\n" +
		body
	require.NoError(t, os.WriteFile(path, []byte(script), 0755))
	return path
}

const fakeSpecs = `echo 'some log line'
echo '{"name":"test one","source":"openshift:payload:fake"}'
echo '{"name":"test two","source":"openshift:payload:fake"}'
`

func TestTestBinaryListRegisteredTests(t *testing.T) {
	t.Setenv("KUBECONFIG", "/real/cluster/kubeconfig")
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")

	tests := []struct {
		name         string
		body         string
		wantNames    []string
		wantFallback bool
		wantErr      bool
	}{
		{
			name: "lists without a kubeconfig",
			body: `if [ -n "$KUBECONFIG" ]; then echo "kubeconfig leaked: $KUBECONFIG" >&2; exit 5; fi` + "\n" +
				fakeSpecs,
			wantNames: []string{"test one", "test two"},
		},
		{
			name: "falls back to a dummy kubeconfig",
			body: `if [ -z "$KUBECONFIG" ]; then echo "panic: KUBECONFIG is empty"; exit 2; fi` + "\n" +
				`grep -q "server: https://127.0.0.1:1" "$KUBECONFIG" || exit 6` + "\n" +
				`grep -q "token\|password\|client-certificate" "$KUBECONFIG" && exit 7` + "\n" +
				fakeSpecs,
			wantNames:    []string{"test one", "test two"},
			wantFallback: true,
		},
		{
			name:      "accepts zero tests",
			body:      "echo 'nothing registered'\n",
			wantNames: nil,
		},
		{
			name:         "fails when both attempts fail",
			body:         "echo 'boom'\nexit 1\n",
			wantFallback: true,
			wantErr:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &TestBinary{imageTag: "fake", binaryPath: writeFakeExtension(t, tt.body)}
			specs, usedFallback, err := b.ListRegisteredTests(context.Background())
			assert.Equal(t, tt.wantFallback, usedFallback)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "boom")
				return
			}
			require.NoError(t, err)
			var names []string
			for _, s := range specs {
				names = append(names, s.Name)
				assert.Same(t, b, s.Binary)
			}
			assert.Equal(t, tt.wantNames, names)
		})
	}
}

func TestTestBinariesListRegisteredTests(t *testing.T) {
	good := &TestBinary{
		imageTag:         "good",
		binaryPath:       writeFakeExtension(t, fakeSpecs),
		sourceBinaryPath: "/usr/bin/good-tests-ext.gz",
		imagePullSpec:    "quay.io/openshift/release@sha256:abc",
		releaseImage:     "registry.ci/ocp/release:latest",
		info:             &Extension{Extension: &extension.Extension{APIVersion: "v1.1"}},
	}
	bad := &TestBinary{
		imageTag:   "bad",
		binaryPath: writeFakeExtension(t, "exit 1\n"),
		info:       &Extension{Extension: &extension.Extension{APIVersion: "v1.1"}},
	}

	results := TestBinaries{good, bad}.ListRegisteredTests(context.Background(), 2)
	require.Len(t, results, 2)

	assert.Equal(t, "bad", results[0].ImageTag, "results are sorted by image tag")
	assert.Error(t, results[0].Err)
	assert.Empty(t, results[0].Specs)

	assert.Equal(t, "good", results[1].ImageTag)
	assert.NoError(t, results[1].Err)
	assert.Len(t, results[1].Specs, 2)
	assert.Equal(t, "/usr/bin/good-tests-ext.gz", results[1].BinaryPath)
	assert.Equal(t, "quay.io/openshift/release@sha256:abc", results[1].ImagePullSpec)
	assert.Equal(t, "sha256:abc", results[1].ImageDigest)
	assert.Equal(t, "registry.ci/ocp/release:latest", results[1].ReleaseImage)
	assert.Same(t, good.info, results[1].Info)
}

func TestImageDigest(t *testing.T) {
	assert.Equal(t, "sha256:abc", ImageDigest("quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc"))
	assert.Equal(t, "", ImageDigest("registry.ci.openshift.org/ocp/release:4.22"))
	assert.Equal(t, "", ImageDigest(""))
}

func TestSuiteMembership(t *testing.T) {
	newSpec := func(name, source string, labels ...string) *ExtensionTestSpec {
		return &ExtensionTestSpec{ExtensionTestSpec: &extensiontests.ExtensionTestSpec{
			Name:          name,
			Source:        source,
			Labels:        sets.New[string](labels...),
			CodeLocations: []string{"/go/src/a.go:1"},
		}}
	}
	parallel := newSpec("[sig-a] parallel [Suite:openshift/conformance/parallel]", "openshift:payload:origin")
	serial := newSpec("[sig-a] serial [Serial] [Suite:openshift/conformance/serial]", "openshift:payload:origin", "Serial")
	kube := newSpec("[sig-node] kube test", "openshift:payload:hyperkube", "Conformance")
	specs := ExtensionTestSpecs{parallel, serial, kube}

	suites := []SuiteQualifiers{
		{Name: "openshift/conformance/parallel", Qualifiers: []string{`name.contains("[Suite:openshift/conformance/parallel") && !name.contains("[Serial]")`}},
		{Name: "openshift/conformance", Qualifiers: []string{
			`name.contains("[Suite:openshift/conformance/parallel") && !name.contains("[Serial]")`,
			`name.contains("[Suite:openshift/conformance/serial")`,
		}},
		{Name: "kube/conformance", Qualifiers: []string{`source == "openshift:payload:hyperkube" && labels.exists(l, l == "Conformance")`}},
		{Name: "no-qualifiers"},
		{Name: "broken", Qualifiers: []string{`name.contains(`}},
	}

	membership, err := SuiteMembership(specs, suites)
	require.NoError(t, err)
	assert.Equal(t, []string{"openshift/conformance", "openshift/conformance/parallel"}, membership[parallel])
	assert.Equal(t, []string{"openshift/conformance"}, membership[serial])
	assert.Equal(t, []string{"kube/conformance"}, membership[kube])

	// The registry must agree with the qualifier filter origin applies when running a suite.
	for _, suite := range suites {
		if len(suite.Qualifiers) == 0 || suite.Name == "broken" {
			continue
		}
		filtered, err := FilterWrappedSpecs(specs, suite.Qualifiers)
		require.NoError(t, err)
		for _, spec := range specs {
			inFilter := false
			for _, f := range filtered {
				if f == spec {
					inFilter = true
				}
			}
			assert.Equal(t, inFilter, sets.New[string](membership[spec]...).Has(suite.Name), "suite %s, test %s", suite.Name, spec.Name)
		}
	}
}
