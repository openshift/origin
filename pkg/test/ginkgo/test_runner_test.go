package ginkgo

import (
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/test/extensions"
)

func TestFailureAnnotations(t *testing.T) {
	// trimmed from a real failed test's output
	output := `  STEP: Creating a kubernetes client @ 12/06/26 10:57:44.700
  [FAILED] in [BeforeEach] - k8s.io/kubernetes/openshift-hack/e2e/namespace.go:86 @ 12/06/26 10:58:11.736
  STEP: Collecting events from namespace "e2e-csi-mock-pvc-unused-1053". @ 12/06/26 10:58:11.740
  [FAILED] in [AfterEach] - k8s.io/kubernetes/test/e2e/framework/framework.go:400 @ 12/06/26 10:58:20.000
fail [k8s.io/kubernetes/openshift-hack/e2e/namespace.go:86]: etcdserver: request timed out
second line of the message
`
	got := failureAnnotations(&testRunResult{testOutputBytes: []byte(output)})

	wantFailedAt := time.Date(2026, 12, 6, 10, 58, 11, 736000000, time.Local).UTC().Format(time.RFC3339Nano)
	if got[monitorapi.AnnotationFailedAt] != wantFailedAt {
		t.Errorf("failed-at = %q, want the first [FAILED] time %q", got[monitorapi.AnnotationFailedAt], wantFailedAt)
	}
	wantFailure := "fail [k8s.io/kubernetes/openshift-hack/e2e/namespace.go:86]: etcdserver: request timed out"
	if got[monitorapi.AnnotationFailure] != wantFailure {
		t.Errorf("failure = %q, want %q", got[monitorapi.AnnotationFailure], wantFailure)
	}

	if got := failureAnnotations(&testRunResult{testOutputBytes: []byte("panic: something\n")}); len(got) != 0 {
		t.Errorf("expected no annotations for output without a failure line, got %v", got)
	}

	long := failureAnnotations(&testRunResult{testOutputBytes: []byte("fail [x.go:1]: " + strings.Repeat("a", 2000))})
	if len(long[monitorapi.AnnotationFailure]) != maxFailureAnnotationLength {
		t.Errorf("expected failure truncated to %d, got %d", maxFailureAnnotationLength, len(long[monitorapi.AnnotationFailure]))
	}

	informing := failureAnnotations(&testRunResult{
		testOutputBytes:     []byte(output),
		extensionTestResult: &extensions.ExtensionTestResult{ExtensionTestResult: &extensiontests.ExtensionTestResult{Lifecycle: extensiontests.LifecycleInforming}},
	})
	if informing[monitorapi.AnnotationInforming] != "true" {
		t.Errorf("expected informing annotation, got %v", informing)
	}
	if _, ok := got[monitorapi.AnnotationInforming]; ok {
		t.Errorf("expected no informing annotation for a blocking test, got %v", got)
	}
}
