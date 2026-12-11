package ginkgo

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/stretchr/testify/require"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	"github.com/openshift/origin/pkg/dataloader"
	"github.com/openshift/origin/pkg/monitor"
	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/test/extensions"
)

// TestOrderedGroupExtension builds a real extension (testdata/orderedgroup) and runs its group through
// origin's discovery, planning and RunUnit, without a cluster: per-member results, timestamps and monitor
// events for each failure scenario, and per-occurrence retry histories.
func TestOrderedGroupExtension(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "extension")
	build := exec.Command("go", "build", "-o", binary, "./testdata/orderedgroup")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	ctx := context.Background()
	t.Setenv("OPENSHIFT_SKIP_EXTERNAL_TESTS", "")
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "no-cluster"))
	cleanup, binaries, _, err := extensions.ExtractAllTestBinaries(ctx, 1, []string{binary}, true)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	require.Len(t, binaries, 1)
	_, err = binaries[0].Info(ctx)
	require.NoError(t, err)
	specs, err := binaries[0].ListTests(ctx, extensions.EnvironmentFlags{})
	require.NoError(t, err)
	require.Len(t, specs, 2)
	slices.SortFunc(specs, func(a, b *extensions.ExtensionTestSpec) int { return strings.Compare(b.Name, a.Name) })

	// The parent requests B before A; the child still runs A first. b and a are the expected results.
	for _, tt := range []struct {
		scenario   string
		b, a       extensiontests.Result
		diagnostic string
	}{
		{"complete", extensiontests.ResultPassed, extensiontests.ResultPassed, ""},
		{"partial output", extensiontests.ResultPassed, extensiontests.ResultFailed, "no result"},
		{"first member fails", extensiontests.ResultSkipped, extensiontests.ResultFailed, "step A failed"},
		{"suite hook failure", extensiontests.ResultFailed, extensiontests.ResultFailed, "publication failed"},
		{"failed BeforeAll", extensiontests.ResultSkipped, extensiontests.ResultFailed, "setup failed in BeforeAll"},
		{"precondition skip", extensiontests.ResultSkipped, extensiontests.ResultPassed, "precondition not met"},
	} {
		t.Run(tt.scenario, func(t *testing.T) {
			t.Setenv("ORDERED_GROUP_SCENARIO", tt.scenario)
			tests, err := extensionTestSpecsToOriginTestCases(specs)
			require.NoError(t, err)
			units, err := planUnits(tests, countGroupMembers(specs), "example")
			require.NoError(t, err)
			require.Len(t, units, 1)
			require.Equal(t, []string{"ordered B", "ordered A"}, memberNames(units[0]))
			rec := monitor.NewRecorder()
			r := &testSuiteRunnerImpl{
				commandContext:        newCommandContext(nil, time.Minute),
				testOutput:            newTestOutputConfig(&sync.Mutex{}, io.Discard, rec, false),
				testSuiteProgress:     newTestSuiteProgress(2),
				maybeAbortOnFailureFn: neverAbort,
			}
			r.RunUnit(ctx, units[0])
			events := rec.Intervals(time.Time{}, time.Now())
			require.Len(t, events, 4)
			for i, tc := range tests {
				require.NotNil(t, tc.extensionTestResult)
				require.Equal(t, []extensiontests.Result{tt.b, tt.a}[i], tc.extensionTestResult.Result, "%s", tc.testOutputBytes)
				require.True(t, isBlockingFailure(tc), "members keep the blocking lifecycle from the listing")
				require.False(t, tc.start.IsZero())
				require.False(t, tc.end.Before(tc.start))
				got := map[monitorapi.IntervalReason]time.Time{}
				for _, event := range events {
					if event.Locator.Keys[monitorapi.LocatorE2ETestKey] == tc.name {
						require.True(t, event.From.Equal(event.To))
						got[event.Message.Reason] = event.From
					}
				}
				require.True(t, tc.start.Equal(got[monitorapi.E2ETestStarted]))
				require.True(t, tc.end.Equal(got[monitorapi.E2ETestFinished]))
			}
			if tt.diagnostic != "" {
				require.Contains(t, string(tests[0].testOutputBytes)+string(tests[1].testOutputBytes), tt.diagnostic)
			}
		})
	}

	t.Run("retry histories follow each scheduled occurrence", func(t *testing.T) {
		t.Setenv("ORDERED_GROUP_SCENARIO", "singleton retry")
		first, err := extensionTestSpecsToOriginTestCases(specs[:1])
		require.NoError(t, err)
		repeated := append(copyTests(first), copyTests(first)...)
		grouped := copyTests(first)[0]
		failures := append(repeated, grouped)
		for _, tc := range failures {
			tc.failed = true
		}
		opt := &GinkgoRunSuiteOptions{
			JUnitDir:      t.TempDir(),
			RetryStrategy: &RetryOnceStrategy{AllowedRetryTests: map[string]bool{first[0].name: true}},
			IOStreams:     genericclioptions.IOStreams{Out: io.Discard},
		}
		all, remaining, flaky := opt.performRetries(ctx, failures, failures, map[*testCase]struct{}{grouped: {}},
			newCommandContext(nil, time.Minute), 1, newTestOutputConfig(&sync.Mutex{}, io.Discard, monitor.NewRecorder(), false), neverAbort)
		require.Len(t, all, 5)
		require.Equal(t, 2, flaky)
		require.Len(t, remaining, 1)
		require.Same(t, grouped, remaining[0])
		require.Same(t, repeated[0], all[3].previous)
		require.Same(t, repeated[1], all[4].previous)
		files, err := filepath.Glob(filepath.Join(opt.JUnitDir, "retry-statistics-*.json"))
		require.NoError(t, err)
		require.Len(t, files, 1)
		data, err := os.ReadFile(files[0])
		require.NoError(t, err)
		var stats dataloader.DataFile
		require.NoError(t, json.Unmarshal(data, &stats))
		require.Len(t, stats.Rows, 2)
		for _, row := range stats.Rows {
			require.Equal(t, first[0].name, row["TestName"])
			require.Equal(t, "2", row["TotalAttempts"])
			require.Equal(t, "flaky", row["FinalOutcome"])
		}
	})
}
