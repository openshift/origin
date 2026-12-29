package extensions

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		"TEST_CSI_DRIVER_FILES=/manifests/aws-ebs.yaml",
		"TEST_OCP_CSI_DRIVER_FILES=/manifests/ocp-aws-ebs.yaml",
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
			cmd := registryListCommand(context.Background(), "/bin/ext", tt.kubeconfig, environ)
			assert.Equal(t, []string{"/bin/ext", "list", "-o", "jsonl"}, cmd.Args, "registry listing must not pass environment flags")
			assert.Equal(t, tt.wantEnv, cmd.Env)
		})
	}
}

func TestSetPayloadReleaseImage(t *testing.T) {
	extracted := &TestBinary{imageTag: "hyperkube", binaryPath: "/cache/k8s-tests-ext", imagePullSpec: "quay.io/ocp@sha256:abc"}
	self := &TestBinary{imageTag: "tests", binaryPath: os.Args[0]}
	overridden := &TestBinary{imageTag: "cluster-dns-operator", binaryPath: "/home/dev/dns-tests-ext"}

	setPayloadReleaseImage([]*TestBinary{extracted, self, overridden}, "registry.ci/ocp/release:5.2")
	assert.Equal(t, "registry.ci/ocp/release:5.2", extracted.releaseImage)
	assert.Equal(t, "registry.ci/ocp/release:5.2", self.releaseImage)
	assert.Equal(t, "", overridden.releaseImage, "a local override did not come from the payload")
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

// writeFakeExtension writes a shell script that behaves like an OTE binary's list command. The
// script's body sees HAS_KUBECONFIG=1 when it was given the dummy kubeconfig, after the header has
// checked that the dummy is credential-free and that no real cluster settings leaked through.
func writeFakeExtension(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-tests-ext")
	script := "#!/bin/sh\n" +
		`if [ "$*" != "list -o jsonl" ]; then echo "unexpected args: $*" >&2; exit 3; fi` + "\n" +
		`if [ -n "$KUBERNETES_SERVICE_HOST" ]; then echo "in-cluster env leaked" >&2; exit 4; fi` + "\n" +
		`HAS_KUBECONFIG=0` + "\n" +
		`if [ -n "$KUBECONFIG" ]; then` + "\n" +
		`  grep -q "server: https://127.0.0.1:1" "$KUBECONFIG" || { echo "not the dummy kubeconfig: $KUBECONFIG" >&2; exit 5; }` + "\n" +
		`  grep -q "token\|password\|client-certificate" "$KUBECONFIG" && exit 6` + "\n" +
		`  HAS_KUBECONFIG=1` + "\n" +
		`fi` + "\n" +
		body
	require.NoError(t, os.WriteFile(path, []byte(script), 0755))
	return path
}

func fakeSpecLines(names ...string) string {
	var b strings.Builder
	b.WriteString("echo 'some log line'\n")
	for _, name := range names {
		b.WriteString(`echo '{"name":"` + name + `","source":"openshift:payload:fake"}'` + "\n")
	}
	return b.String()
}

// withKubeconfig emits withKC when the dummy kubeconfig is set, and withoutKC otherwise.
func withKubeconfig(withKC, withoutKC string) string {
	return "if [ \"$HAS_KUBECONFIG\" = 1 ]; then\n" + withKC + "else\n" + withoutKC + "fi\n"
}

func TestTestBinaryListRegistered(t *testing.T) {
	t.Setenv("KUBECONFIG", "/real/cluster/kubeconfig")
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")

	kubeconfig, cleanup, err := writeRegistryDummyKubeconfig()
	require.NoError(t, err)
	defer cleanup()

	tests := []struct {
		name           string
		body           string
		wantListedWith map[string]string
		wantNoKCCount  int
		wantDummyCount int
		wantNoKCErr    bool
		wantDummyErr   bool
		wantErr        bool
	}{
		{
			name:           "same tests either way",
			body:           fakeSpecLines("a", "b"),
			wantListedWith: map[string]string{"a": ListedWithBoth, "b": ListedWithBoth},
			wantNoKCCount:  2,
			wantDummyCount: 2,
		},
		{
			name:           "prints a message and exits 0 without a kubeconfig, like cluster-dns-operator",
			body:           withKubeconfig(fakeSpecLines("a", "b"), "echo 'Please set KUBECONFIG first!'\n"),
			wantListedWith: map[string]string{"a": ListedWithDummyKubeconfig, "b": ListedWithDummyKubeconfig},
			wantDummyCount: 2,
		},
		{
			name:           "drops some tests without a kubeconfig, like origin",
			body:           withKubeconfig(fakeSpecLines("a", "router"), fakeSpecLines("a")),
			wantListedWith: map[string]string{"a": ListedWithBoth, "router": ListedWithDummyKubeconfig},
			wantNoKCCount:  1,
			wantDummyCount: 2,
		},
		{
			name:           "lists more without a kubeconfig, like ovn-kubernetes",
			body:           withKubeconfig(fakeSpecLines("a"), fakeSpecLines("a", "evpn")),
			wantListedWith: map[string]string{"a": ListedWithBoth, "evpn": ListedWithNoKubeconfig},
			wantNoKCCount:  2,
			wantDummyCount: 1,
		},
		{
			name:           "panics without a kubeconfig, like ccm-aws",
			body:           withKubeconfig(fakeSpecLines("a"), "echo 'panic: KUBECONFIG is empty'\nexit 2\n"),
			wantListedWith: map[string]string{"a": ListedWithDummyKubeconfig},
			wantDummyCount: 1,
			wantNoKCErr:    true,
		},
		{
			name:           "accepts zero tests",
			body:           "echo 'nothing registered'\n",
			wantListedWith: map[string]string{},
		},
		{
			name:         "fails when both listings fail",
			body:         "echo 'boom'\nexit 1\n",
			wantNoKCErr:  true,
			wantDummyErr: true,
			wantErr:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &TestBinary{imageTag: "fake", binaryPath: writeFakeExtension(t, tt.body), info: &Extension{Extension: &extension.Extension{}}}
			result := &RegisteredBinary{}
			b.listRegistered(context.Background(), result, kubeconfig, nil)

			assert.Equal(t, tt.wantNoKCErr, result.NoKubeconfigErr != nil, "no-kubeconfig error: %v", result.NoKubeconfigErr)
			assert.Equal(t, tt.wantDummyErr, result.DummyKubeconfigErr != nil, "dummy-kubeconfig error: %v", result.DummyKubeconfigErr)
			if tt.wantErr {
				require.Error(t, result.Err)
				assert.Contains(t, result.Err.Error(), "boom")
				assert.Empty(t, result.Specs)
				return
			}
			require.NoError(t, result.Err)
			assert.Equal(t, tt.wantNoKCCount, result.NoKubeconfigTestCount)
			assert.Equal(t, tt.wantDummyCount, result.DummyKubeconfigTestCount)

			listedWith := map[string]string{}
			for _, s := range result.Specs {
				listedWith[s.Name] = result.ListedWith[s]
				assert.Same(t, b, s.Binary)
			}
			assert.Equal(t, tt.wantListedWith, listedWith)
		})
	}
}

func TestUnionRegisteredSpecs(t *testing.T) {
	spec := func(name string) *ExtensionTestSpec {
		return &ExtensionTestSpec{ExtensionTestSpec: &extensiontests.ExtensionTestSpec{Name: name}}
	}
	noKC := ExtensionTestSpecs{spec("dup"), spec("dup"), spec("only-no-kc"), spec("shared")}
	dummy := ExtensionTestSpecs{spec("shared"), spec("dup"), spec("only-dummy")}

	specs, listedWith := unionRegisteredSpecs(noKC, dummy)
	var got []string
	for _, s := range specs {
		got = append(got, s.Name+"="+listedWith[s])
	}
	assert.Equal(t, []string{
		"dup=" + ListedWithBoth,
		"dup=" + ListedWithNoKubeconfig,
		"only-no-kc=" + ListedWithNoKubeconfig,
		"shared=" + ListedWithBoth,
		"only-dummy=" + ListedWithDummyKubeconfig,
	}, got, "a name registered twice keeps both copies")
}

func TestListRegisteredKillsHungBinary(t *testing.T) {
	original := registryListTimeout
	registryListTimeout = 500 * time.Millisecond
	defer func() { registryListTimeout = original }()

	// Ignores SIGINT, so only a kill stops it.
	b := &TestBinary{imageTag: "hung", binaryPath: writeFakeExtension(t, "trap '' INT TERM\nexec sleep 60\n")}
	start := time.Now()
	_, err := b.listRegisteredOnce(context.Background(), "")
	require.Error(t, err)
	assert.Less(t, time.Since(start), 15*time.Second)
}

func TestTestBinariesListRegisteredTests(t *testing.T) {
	good := &TestBinary{
		imageTag:         "good",
		binaryPath:       writeFakeExtension(t, fakeSpecLines("a", "b")),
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

func TestTestBinariesListRegisteredTestsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	binaries := TestBinaries{
		{imageTag: "a", binaryPath: "/nonexistent/a"},
		{imageTag: "b", binaryPath: "/nonexistent/b"},
	}

	results := binaries.ListRegisteredTests(ctx, 1)
	require.Len(t, results, 2, "every binary gets a summary row even if it was never listed")
	for _, r := range results {
		require.Error(t, r.Err)
		assert.ErrorIs(t, r.Err, context.Canceled)
	}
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
