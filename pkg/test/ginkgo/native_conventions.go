package ginkgo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/sirupsen/logrus"

	"github.com/openshift/origin/pkg/test/extensions"
	"github.com/openshift/origin/pkg/test/ginkgo/junitapi"
)

// maxReportedViolations keeps a binary with many violations from flooding the junit.
const maxReportedViolations = 50

// verifyNativeConventions reports, per extension binary, whether its Ginkgo specs follow the conventions OTE
// needs to run them as a native Ginkgo suite. Problems are flakes for now: visible in CI without failing jobs.
// Binaries enforce the same check in their own presubmits with `<binary> verify`.
func verifyNativeConventions(ctx context.Context, specs extensions.ExtensionTestSpecs) []*junitapi.JUnitTestCase {
	binaries := map[string]*extensions.TestBinary{}
	for _, spec := range specs {
		if spec.Binary != nil {
			binaries[spec.Binary.Name()] = spec.Binary
		}
	}
	names := make([]string, 0, len(binaries))
	for name := range binaries {
		names = append(names, name)
	}
	sort.Strings(names)

	problems := make([]string, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			problems[i] = nativeConventionProblems(ctx, binaries[name])
		}()
	}
	wg.Wait()

	var testCases []*junitapi.JUnitTestCase
	for i, name := range names {
		testName := fmt.Sprintf("[sig-ci][OTE] extension binary %s follows native Ginkgo conventions", name)
		testCases = append(testCases, &junitapi.JUnitTestCase{Name: testName})
		if problems[i] != "" {
			logrus.Warnf("%s does not follow native Ginkgo conventions", name)
			testCases = append(testCases, &junitapi.JUnitTestCase{
				Name:          testName,
				FailureOutput: &junitapi.FailureOutput{Output: problems[i]},
			})
		}
	}
	return testCases
}

func nativeConventionProblems(ctx context.Context, binary *extensions.TestBinary) string {
	if !binary.SupportsNative(ctx) {
		return fmt.Sprintf("%s does not implement run-native; rebuild it against a current openshift-tests-extension", binary.Name())
	}
	violations, err := binary.VerifyNativeConventions(ctx)
	if errors.Is(err, extensions.ErrVerifyUnsupported) {
		return fmt.Sprintf("%s does not implement verify; rebuild it against a current openshift-tests-extension", binary.Name())
	}
	if err != nil {
		return err.Error()
	}
	if len(violations) == 0 {
		return ""
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "%d native Ginkgo convention violations; run `%s verify` locally for the full list:\n\n", len(violations), binary.Name())
	for i, v := range violations {
		if i == maxReportedViolations {
			fmt.Fprintf(&msg, "... and %d more\n", len(violations)-i)
			break
		}
		fmt.Fprintf(&msg, "%s\n", v)
	}
	return msg.String()
}
