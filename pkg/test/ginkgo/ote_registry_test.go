package ginkgo

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/origin/pkg/dataloader"
	"github.com/openshift/origin/pkg/test/extensions"
)

func newRegistrySpec(name string, labels []string, codeLocations ...string) *extensions.ExtensionTestSpec {
	return &extensions.ExtensionTestSpec{ExtensionTestSpec: &extensiontests.ExtensionTestSpec{
		Name:          name,
		Source:        "openshift:payload:hyperkube",
		Labels:        sets.New[string](labels...),
		Lifecycle:     extensiontests.LifecycleInforming,
		CodeLocations: codeLocations,
		EnvironmentSelector: extensiontests.EnvironmentSelector{
			Include: `platform=="aws"`,
			Exclude: `topology=="External"`,
		},
	}}
}

func newRegisteredBinary(specs ...*extensions.ExtensionTestSpec) *extensions.RegisteredBinary {
	return &extensions.RegisteredBinary{
		ImageTag:      "hyperkube",
		BinaryPath:    "/usr/bin/k8s-tests-ext.gz",
		ImagePullSpec: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc",
		ImageDigest:   "sha256:abc",
		ReleaseImage:  "registry.ci.openshift.org/ocp/release:4.22.0-0.nightly",
		Info: &extensions.Extension{
			Extension: &extension.Extension{
				APIVersion: "v1.1",
				Component:  extension.Component{Product: "openshift", Kind: "payload", Name: "hyperkube"},
				Suites: []extension.Suite{
					{Name: "kubernetes/conformance", Parents: []string{"openshift/conformance/parallel"}, Qualifiers: []string{`labels.exists(l, l=="Conformance")`}},
				},
			},
			Source: extensions.Source{Source: &extension.Source{Commit: "deadbeef", BuildDate: "2026-12-15T00:00:00Z"}},
		},
		Specs: specs,
	}
}

func TestRegisteredTestsDataFile(t *testing.T) {
	withSuites := newRegistrySpec("[sig-node] a", []string{"Serial", "Conformance"}, "/vendor/framework.go:10", "/test/e2e/node/a.go:42")
	withSuites.OriginalName = "[sig-node] old name for a"
	noSuites := newRegistrySpec("[sig-node] b", nil)
	binary := newRegisteredBinary(withSuites, noSuites)
	binary.ListedWith = map[*extensions.ExtensionTestSpec]string{
		withSuites: extensions.ListedWithBoth,
		noSuites:   extensions.ListedWithDummyKubeconfig,
	}
	failed := &extensions.RegisteredBinary{ImageTag: "broken", Err: errors.New("boom")}

	membership := map[*extensions.ExtensionTestSpec][]string{
		withSuites: {"kubernetes/conformance", "openshift/conformance"},
	}
	dataFile := registeredTestsDataFile([]*extensions.RegisteredBinary{binary, failed}, membership)

	assert.Equal(t, "ote_registered_tests", dataFile.TableName)
	require.Len(t, dataFile.Rows, 2, "one row per registered test; failed binaries contribute none")
	for _, row := range dataFile.Rows {
		for column := range row {
			assert.Contains(t, dataFile.Schema, column, "every column must be in the schema")
		}
	}

	assert.Equal(t, map[string]string{
		"TestName":                   "[sig-node] a",
		"OriginalName":               "[sig-node] old name for a",
		"Lifecycle":                  "informing",
		"Labels":                     `["Conformance","Serial"]`,
		"Source":                     "openshift:payload:hyperkube",
		"EnvironmentSelectorInclude": `platform=="aws"`,
		"EnvironmentSelectorExclude": `topology=="External"`,
		"CodeLocation":               "/test/e2e/node/a.go:42",
		"Suites":                     `["kubernetes/conformance","openshift/conformance"]`,
		"ListedWith":                 "both",
		"ImageTag":                   "hyperkube",
		"BinaryPath":                 "/usr/bin/k8s-tests-ext.gz",
		"ImageDigest":                "sha256:abc",
		"ImagePullSpec":              "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc",
		"ReleaseImage":               "registry.ci.openshift.org/ocp/release:4.22.0-0.nightly",
		"Component":                  "openshift:payload:hyperkube",
		"SourceCommit":               "deadbeef",
		"BuildDate":                  "2026-12-15T00:00:00Z",
	}, dataFile.Rows[0])

	assert.Equal(t, "[]", dataFile.Rows[1]["Labels"])
	assert.Equal(t, "[]", dataFile.Rows[1]["Suites"])
	assert.Equal(t, "", dataFile.Rows[1]["CodeLocation"])
	assert.Equal(t, "dummy-kubeconfig", dataFile.Rows[1]["ListedWith"])
	assert.Equal(t, "", dataFile.Rows[1]["OriginalName"], "most tests have never been renamed")
}

func TestRegisteredBinariesDataFile(t *testing.T) {
	a := newRegistrySpec("a", nil)
	b := newRegistrySpec("b", nil)
	forward := newRegisteredBinary(a, b)
	reversed := newRegisteredBinary(b, a)
	forward.NoKubeconfigTestCount = 1
	forward.DummyKubeconfigTestCount = 2
	empty := newRegisteredBinary()
	empty.NoKubeconfigErr = errors.New("panic: KUBECONFIG is empty")
	failed := &extensions.RegisteredBinary{ImageTag: "broken", BinaryPath: "/usr/bin/broken-tests-ext.gz", Err: errors.New("boom")}

	dataFile := registeredBinariesDataFile([]*extensions.RegisteredBinary{forward, reversed, empty, failed})
	assert.Equal(t, "ote_registered_binaries", dataFile.TableName)
	require.Len(t, dataFile.Rows, 4)
	for _, row := range dataFile.Rows {
		for column := range row {
			assert.Contains(t, dataFile.Schema, column, "every column must be in the schema")
		}
	}

	assert.Equal(t, "2", dataFile.Rows[0]["TestCount"])
	assert.Equal(t, dataFile.Rows[0]["TestNamesHash"], dataFile.Rows[1]["TestNamesHash"], "hash must not depend on list order")
	assert.NotEqual(t, dataFile.Rows[0]["TestNamesHash"], dataFile.Rows[2]["TestNamesHash"])
	assert.Equal(t, "openshift:payload:hyperkube", dataFile.Rows[0]["Component"])
	assert.Equal(t, "v1.1", dataFile.Rows[0]["APIVersion"])
	assert.Equal(t, "1", dataFile.Rows[0]["NoKubeconfigTestCount"])
	assert.Equal(t, "2", dataFile.Rows[0]["DummyKubeconfigTestCount"])
	assert.Equal(t, "", dataFile.Rows[0]["ListError"])
	assert.Equal(t, "", dataFile.Rows[0]["NoKubeconfigError"])

	var suites []registeredSuite
	require.NoError(t, json.Unmarshal([]byte(dataFile.Rows[0]["InfoSuites"]), &suites))
	assert.Equal(t, []registeredSuite{{
		Name:       "kubernetes/conformance",
		Parents:    []string{"openshift/conformance/parallel"},
		Qualifiers: []string{`labels.exists(l, l=="Conformance")`},
	}}, suites)

	assert.Equal(t, "0", dataFile.Rows[2]["TestCount"])
	assert.Equal(t, "panic: KUBECONFIG is empty", dataFile.Rows[2]["NoKubeconfigError"])
	assert.Equal(t, "", dataFile.Rows[2]["ListError"], "one failed listing is not a failure of the binary")

	assert.Equal(t, "0", dataFile.Rows[3]["TestCount"])
	assert.Equal(t, "boom", dataFile.Rows[3]["ListError"])
	assert.Equal(t, "[]", dataFile.Rows[3]["InfoSuites"])
	assert.Equal(t, "", dataFile.Rows[3]["Component"])
}

func TestRecordOTERegistry(t *testing.T) {
	tests := []struct {
		name     string
		envValue string
		want     bool
	}{
		{name: "nothing by default", envValue: ""},
		{name: "nothing when disabled", envValue: "false"},
		{name: "nothing when invalid", envValue: "tru"},
		{name: "both files when enabled", envValue: "true", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(recordRegistryEnvVar, tt.envValue)
			dir := filepath.Join(t.TempDir(), "junit")

			recordOTERegistry(t.Context(), extensions.TestBinaries{}, 1, nil, dir)

			if !tt.want {
				_, err := os.Stat(dir)
				assert.True(t, os.IsNotExist(err), "nothing should be written, not even the artifact dir")
				return
			}

			binaryFiles, err := filepath.Glob(filepath.Join(dir, "ote-registered-binaries_*-"+dataloader.AutoDataLoaderSuffix))
			require.NoError(t, err)
			assert.Len(t, binaryFiles, 1)

			testFiles, err := filepath.Glob(filepath.Join(dir, "ote-registered-tests_*-"+dataloader.AutoDataLoaderSuffix))
			require.NoError(t, err)
			require.Len(t, testFiles, 1)
			content, err := os.ReadFile(testFiles[0])
			require.NoError(t, err)
			var dataFile dataloader.DataFile
			require.NoError(t, json.Unmarshal(content, &dataFile))
			assert.Equal(t, "ote_registered_tests", dataFile.TableName)
		})
	}
}

func TestShouldRecordRegistry(t *testing.T) {
	for value, want := range map[string]bool{"": false, "false": false, "0": false, "true": true, "1": true, "tru": false} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(recordRegistryEnvVar, value)
			assert.Equal(t, want, shouldRecordRegistry())
		})
	}
}

func TestSuiteQualifiers(t *testing.T) {
	suites := []*TestSuite{
		{Name: "openshift/conformance", Qualifiers: []string{"a", "b"}},
		{Name: "all"},
	}
	assert.Equal(t, []extensions.SuiteQualifiers{
		{Name: "openshift/conformance", Qualifiers: []string{"a", "b"}},
		{Name: "all"},
	}, suiteQualifiers(suites))
}
