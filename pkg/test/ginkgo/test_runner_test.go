package ginkgo

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

	// ginkgo drops trailing zeros in the fraction, and the first failure wins over later cleanup failures
	for _, tc := range []struct{ printed, want string }{
		{"10:58:11.73", "2026-12-06T10:58:11.73"},
		{"10:58:11.7", "2026-12-06T10:58:11.7"},
		{"10:58:11", "2026-12-06T10:58:11"},
	} {
		out := "  [FAILED] in [It] - foo.go:1 @ 12/06/26 " + tc.printed + "\n" +
			"  [FAILED] in [AfterEach] - bar.go:2 @ 12/06/26 10:59:00.123\n" +
			"fail [foo.go:1]: etcdserver: request timed out\n"
		want, err := time.ParseInLocation("2006-01-02T15:04:05", tc.want, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		if got := failureAnnotations(&testRunResult{testOutputBytes: []byte(out)})[monitorapi.AnnotationFailedAt]; got != want.UTC().Format(time.RFC3339Nano) {
			t.Errorf("failed-at for %q = %q, want %q", tc.printed, got, want.UTC().Format(time.RFC3339Nano))
		}
	}

	// truncation never splits a multi-byte rune
	euro := failureAnnotations(&testRunResult{testOutputBytes: []byte("fail [x.go:1]: " + strings.Repeat("a", maxFailureAnnotationLength-len("fail [x.go:1]: ")-1) + "€€€")})
	if f := euro[monitorapi.AnnotationFailure]; !utf8.ValidString(f) || len(f) > maxFailureAnnotationLength {
		t.Errorf("truncated failure is invalid UTF-8 or too long (%d bytes)", len(f))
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
