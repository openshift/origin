package ginkgo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"
	"github.com/sirupsen/logrus"

	"github.com/openshift/origin/pkg/dataloader"
	"github.com/openshift/origin/pkg/test/extensions"
)

// recordRegistryEnvVar enables writing one row per registered test. It is meant for a single job per
// release: thousands of runs a day writing ~10k rows each would be far more than we need.
const recordRegistryEnvVar = "OPENSHIFT_TESTS_RECORD_REGISTRY"

// recordOTERegistry writes the per-binary registry summary on every run, and the full list of
// registered tests when recordRegistryEnvVar is set. It never fails the run.
func recordOTERegistry(ctx context.Context, binaries extensions.TestBinaries, parallelism int, suites []*TestSuite, artifactDir string) {
	start := time.Now()
	if err := os.MkdirAll(artifactDir, 0755); err != nil {
		logrus.WithError(err).Warn("Unable to create artifact dir for the OTE registry")
		return
	}
	timeSuffix := fmt.Sprintf("_%s", start.UTC().Format("20060102-150405"))

	registered := binaries.ListRegisteredTests(ctx, parallelism)

	binariesFile := filepath.Join(artifactDir, fmt.Sprintf("ote-registered-binaries%s-%s", timeSuffix, dataloader.AutoDataLoaderSuffix))
	if err := dataloader.WriteDataFile(binariesFile, registeredBinariesDataFile(registered)); err != nil {
		logrus.WithError(err).Warnf("unable to write data file: %s", binariesFile)
	}

	recordTests := shouldRecordRegistryTests()
	if !recordTests {
		logrus.Infof("Recorded OTE registry summary for %d binaries in %v", len(registered), time.Since(start))
		return
	}

	var allSpecs extensions.ExtensionTestSpecs
	for _, r := range registered {
		allSpecs = append(allSpecs, r.Specs...)
	}
	if len(suites) == 0 {
		logrus.Warn("No suites available, registered tests will be recorded without suite membership")
	}
	membership, err := extensions.SuiteMembership(allSpecs, suiteQualifiers(suites))
	if err != nil {
		logrus.WithError(err).Warn("Unable to evaluate suite membership, registered tests will be recorded without it")
	}

	testsFile := filepath.Join(artifactDir, fmt.Sprintf("ote-registered-tests%s-%s", timeSuffix, dataloader.AutoDataLoaderSuffix))
	if err := dataloader.WriteDataFile(testsFile, registeredTestsDataFile(registered, membership)); err != nil {
		logrus.WithError(err).Warnf("unable to write data file: %s", testsFile)
		return
	}
	logrus.Infof("Recorded %d registered tests from %d binaries in %v", len(allSpecs), len(registered), time.Since(start))
}

func shouldRecordRegistryTests() bool {
	value := os.Getenv(recordRegistryEnvVar)
	if value == "" {
		return false
	}
	record, err := strconv.ParseBool(value)
	if err != nil {
		logrus.WithError(err).Warnf("Invalid %s value %q, recording only the registry summary", recordRegistryEnvVar, value)
		return false
	}
	return record
}

func suiteQualifiers(suites []*TestSuite) []extensions.SuiteQualifiers {
	result := make([]extensions.SuiteQualifiers, 0, len(suites))
	for _, s := range suites {
		result = append(result, extensions.SuiteQualifiers{Name: s.Name, Qualifiers: s.Qualifiers})
	}
	return result
}

// binaryColumns are the details shared by both registry tables, describing where a test binary came from.
func binaryColumns(r *extensions.RegisteredBinary) map[string]string {
	row := map[string]string{
		"ImageTag":      r.ImageTag,
		"BinaryPath":    r.BinaryPath,
		"ImageDigest":   r.ImageDigest,
		"ImagePullSpec": r.ImagePullSpec,
		"ReleaseImage":  r.ReleaseImage,
	}
	if r.Info != nil {
		if r.Info.Extension != nil {
			c := r.Info.Component
			row["Component"] = fmt.Sprintf("%s:%s:%s", c.Product, c.Kind, c.Name)
		}
		if r.Info.Source.Source != nil {
			row["SourceCommit"] = r.Info.Source.Commit
			row["BuildDate"] = r.Info.Source.BuildDate
		}
	}
	return row
}

var binaryColumnsSchema = map[string]dataloader.DataType{
	"ImageTag":      dataloader.DataTypeString,
	"BinaryPath":    dataloader.DataTypeString,
	"ImageDigest":   dataloader.DataTypeString,
	"ImagePullSpec": dataloader.DataTypeString,
	"ReleaseImage":  dataloader.DataTypeString,
	"Component":     dataloader.DataTypeString,
	"SourceCommit":  dataloader.DataTypeString,
	"BuildDate":     dataloader.DataTypeString,
}

func registeredTestsDataFile(registered []*extensions.RegisteredBinary, membership map[*extensions.ExtensionTestSpec][]string) dataloader.DataFile {
	schema := map[string]dataloader.DataType{
		"TestName":                   dataloader.DataTypeString,
		"OriginalName":               dataloader.DataTypeString,
		"Lifecycle":                  dataloader.DataTypeString,
		"Labels":                     dataloader.DataTypeJSON,
		"Source":                     dataloader.DataTypeString,
		"EnvironmentSelectorInclude": dataloader.DataTypeString,
		"EnvironmentSelectorExclude": dataloader.DataTypeString,
		"CodeLocation":               dataloader.DataTypeString,
		"Suites":                     dataloader.DataTypeJSON,
		"ListedWith":                 dataloader.DataTypeString,
	}
	for k, v := range binaryColumnsSchema {
		schema[k] = v
	}

	rows := []map[string]string{}
	for _, r := range registered {
		for _, spec := range r.Specs {
			row := binaryColumns(r)
			row["TestName"] = spec.Name
			row["OriginalName"] = spec.OriginalName
			row["Lifecycle"] = string(spec.Lifecycle)
			row["Labels"] = jsonStringArray(sets.List(spec.Labels))
			row["Source"] = spec.Source
			row["EnvironmentSelectorInclude"] = spec.EnvironmentSelector.Include
			row["EnvironmentSelectorExclude"] = spec.EnvironmentSelector.Exclude
			if n := len(spec.CodeLocations); n > 0 {
				row["CodeLocation"] = spec.CodeLocations[n-1]
			}
			row["Suites"] = jsonStringArray(membership[spec])
			row["ListedWith"] = r.ListedWith[spec]
			rows = append(rows, row)
		}
	}

	return dataloader.DataFile{
		TableName: "ote_registered_tests",
		Schema:    schema,
		Rows:      rows,
	}
}

type registeredSuite struct {
	Name       string   `json:"name"`
	Parents    []string `json:"parents,omitempty"`
	Qualifiers []string `json:"qualifiers,omitempty"`
}

func registeredBinariesDataFile(registered []*extensions.RegisteredBinary) dataloader.DataFile {
	schema := map[string]dataloader.DataType{
		"APIVersion":               dataloader.DataTypeString,
		"TestCount":                dataloader.DataTypeInteger,
		"NoKubeconfigTestCount":    dataloader.DataTypeInteger,
		"DummyKubeconfigTestCount": dataloader.DataTypeInteger,
		"TestNamesHash":            dataloader.DataTypeString,
		"InfoSuites":               dataloader.DataTypeJSON,
		"ListError":                dataloader.DataTypeString,
		"NoKubeconfigError":        dataloader.DataTypeString,
		"DummyKubeconfigError":     dataloader.DataTypeString,
	}
	for k, v := range binaryColumnsSchema {
		schema[k] = v
	}

	rows := []map[string]string{}
	for _, r := range registered {
		row := binaryColumns(r)
		row["TestCount"] = strconv.Itoa(len(r.Specs))
		row["TestNamesHash"] = testNamesHash(r.Specs)
		row["NoKubeconfigTestCount"] = strconv.Itoa(r.NoKubeconfigTestCount)
		row["DummyKubeconfigTestCount"] = strconv.Itoa(r.DummyKubeconfigTestCount)
		row["ListError"] = errorString(r.Err)
		row["NoKubeconfigError"] = errorString(r.NoKubeconfigErr)
		row["DummyKubeconfigError"] = errorString(r.DummyKubeconfigErr)

		suites := []registeredSuite{}
		if r.Info != nil && r.Info.Extension != nil {
			row["APIVersion"] = r.Info.APIVersion
			for _, s := range r.Info.Suites {
				suites = append(suites, registeredSuite{Name: s.Name, Parents: s.Parents, Qualifiers: s.Qualifiers})
			}
		}
		suitesJSON, err := json.Marshal(suites)
		if err != nil {
			suitesJSON = []byte("[]")
		}
		row["InfoSuites"] = string(suitesJSON)
		rows = append(rows, row)
	}

	return dataloader.DataFile{
		TableName: "ote_registered_binaries",
		Schema:    schema,
		Rows:      rows,
	}
}

// testNamesHash is a sha256 of the sorted test names, so payloads whose registry didn't change can be
// spotted without storing every name.
func testNamesHash(specs extensions.ExtensionTestSpecs) string {
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	sort.Strings(names)
	sum := sha256.Sum256([]byte(strings.Join(names, "\n")))
	return hex.EncodeToString(sum[:])
}

func jsonStringArray(values []string) string {
	if values == nil {
		values = []string{}
	}
	b, err := json.Marshal(values)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return truncateString(err.Error(), 1000)
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
