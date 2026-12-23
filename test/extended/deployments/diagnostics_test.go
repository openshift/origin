package deployments

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"

	appsv1 "github.com/openshift/api/apps/v1"
)

const testConfigName = "deployment-simple"

func testDeploymentConfig(generation, observedGeneration, latestVersion int64) *appsv1.DeploymentConfig {
	return &appsv1.DeploymentConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testConfigName, Generation: generation},
		Status: appsv1.DeploymentConfigStatus{
			ObservedGeneration: observedGeneration,
			LatestVersion:      latestVersion,
		},
	}
}

func testReplicationController(configName string, version int64, phase string) *corev1.ReplicationController {
	rc := &corev1.ReplicationController{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-%d", configName, version),
			Annotations: map[string]string{
				appsv1.DeploymentConfigAnnotation:  configName,
				appsv1.DeploymentVersionAnnotation: fmt.Sprintf("%d", version),
			},
		},
	}
	if phase != "" {
		rc.Annotations[appsv1.DeploymentStatusAnnotation] = phase
	}
	return rc
}

func testDeployerPod(deploymentName string, phase corev1.PodPhase) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   deploymentName + "-deploy",
			Labels: map[string]string{appsv1.DeployerPodForDeploymentLabel: deploymentName},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// TestFailureSummaryIsFailureOnly pins the invariant that a passing wait emits nothing.
func TestFailureSummaryIsFailureOnly(t *testing.T) {
	observation := newRolloutObservation(testConfigName, 2)
	if summary := observation.failureSummary(nil); summary != "" {
		t.Errorf("expected no diagnostics for a fresh observation of a successful wait, got %q", summary)
	}
	if summary := observation.failureSummary(context.DeadlineExceeded); !strings.Contains(summary, "polls=0 okReads=0 failedReads=0 lastRead=not-attempted lastObservedState=none") {
		t.Errorf("expected a fresh observation to report that no read was attempted, got %q", summary)
	}

	observation.recordState(
		testDeploymentConfig(2, 2, 2),
		[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusComplete))},
		[]corev1.Pod{testDeployerPod(testConfigName+"-1", corev1.PodSucceeded)},
	)

	if summary := observation.failureSummary(nil); summary != "" {
		t.Errorf("expected no diagnostics for a successful wait, got %q", summary)
	}
	if summary := observation.failureSummary(context.DeadlineExceeded); summary == "" {
		t.Error("expected diagnostics for a failed wait, got none")
	}
}

func TestFailureSummaryReportsLastObservedState(t *testing.T) {
	tests := []struct {
		name            string
		observe         func(*rolloutObservation)
		expectSubstrs   []string
		unexpectSubstrs []string
	}{
		{
			name:    "no successful read",
			observe: func(o *rolloutObservation) { o.recordReadFailure(apierrors.NewServiceUnavailable("backend down")) },
			expectSubstrs: []string{
				"dc/deployment-simple never reached deployment version 2",
				"polls=1 okReads=0 failedReads=1 lastRead=server-unavailable",
				"lastObservedState=none",
			},
		},
		{
			name: "successful read with the target deployment missing",
			observe: func(o *rolloutObservation) {
				o.recordState(
					testDeploymentConfig(2, 1, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusComplete))},
					[]corev1.Pod{testDeployerPod(testConfigName+"-1", corev1.PodSucceeded)},
				)
			},
			expectSubstrs: []string{
				"okReads=1 failedReads=0 lastRead=ok",
				"configFound=true generation=2 observedGeneration=1 latestVersion=2 deployments=1",
				"[version=1 phase=Complete deployer=(phase=Succeeded)]",
			},
			unexpectSubstrs: []string{"version=2"},
		},
		{
			name: "successful read with no deployment config object",
			observe: func(o *rolloutObservation) {
				o.recordState(
					testDeploymentConfig(2, 2, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusComplete))},
					nil,
				)
				o.recordState(nil, nil, nil)
			},
			expectSubstrs: []string{
				"okReads=2 failedReads=0 lastRead=ok",
				"configFound=false generation=0 observedGeneration=0 latestVersion=0 deployments=0",
			},
			unexpectSubstrs: []string{"lastObservedState=none", "version=1"},
		},
		{
			name: "last successful read survives later read failures",
			observe: func(o *rolloutObservation) {
				o.recordState(
					testDeploymentConfig(2, 2, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusRunning))},
					nil,
				)
				o.recordReadFailure(apierrors.NewNotFound(schema.GroupResource{Resource: "deploymentconfigs"}, testConfigName))
			},
			expectSubstrs: []string{
				"polls=2 okReads=1 failedReads=1 lastRead=not-found",
				"generation=2 observedGeneration=2 latestVersion=2",
				"[version=1 phase=Running deployer=absent]",
			},
			unexpectSubstrs: []string{"lastObservedState=none"},
		},
		{
			name: "replication controllers of other configs are ignored",
			observe: func(o *rolloutObservation) {
				o.recordState(
					testDeploymentConfig(1, 1, 1),
					[]*corev1.ReplicationController{
						testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusComplete)),
						testReplicationController("other-config", 9, string(appsv1.DeploymentStatusFailed)),
					},
					[]corev1.Pod{testDeployerPod("other-config-9", corev1.PodFailed)},
				)
			},
			expectSubstrs:   []string{"deployments=1", "[version=1 phase=Complete deployer=absent]"},
			unexpectSubstrs: []string{"version=9", "phase=Failed"},
		},
		{
			name: "missing deployment phase annotation",
			observe: func(o *rolloutObservation) {
				o.recordState(
					testDeploymentConfig(2, 2, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, "")},
					nil,
				)
			},
			expectSubstrs: []string{"[version=1 phase=none deployer=absent]"},
		},
		{
			name: "deployer termination metadata is reported",
			observe: func(o *rolloutObservation) {
				pod := testDeployerPod(testConfigName+"-1", corev1.PodFailed)
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name: "deployment",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						Reason:   "Error",
						ExitCode: 1,
					}},
				}}
				o.recordState(
					testDeploymentConfig(2, 2, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusFailed))},
					[]corev1.Pod{pod},
				)
			},
			expectSubstrs: []string{"deployer=(phase=Failed terminated=Error exitCode=1)"},
		},
		{
			name: "running containers are skipped when looking for termination metadata",
			observe: func(o *rolloutObservation) {
				pod := testDeployerPod(testConfigName+"-1", corev1.PodFailed)
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{
					{
						Name:  "sidecar",
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					},
					{
						Name: "deployment",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
							Reason:   "OOMKilled",
							ExitCode: 137,
						}},
					},
				}
				o.recordState(
					testDeploymentConfig(2, 2, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusFailed))},
					[]corev1.Pod{pod},
				)
			},
			expectSubstrs: []string{"deployer=(phase=Failed terminated=OOMKilled exitCode=137)"},
		},
		{
			name: "a running deployer reports no termination metadata",
			observe: func(o *rolloutObservation) {
				pod := testDeployerPod(testConfigName+"-1", corev1.PodRunning)
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name:  "deployment",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}}
				o.recordState(
					testDeploymentConfig(2, 2, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusRunning))},
					[]corev1.Pod{pod},
				)
			},
			expectSubstrs:   []string{"deployer=(phase=Running)"},
			unexpectSubstrs: []string{"terminated=", "exitCode="},
		},
		{
			name: "the newest deployer pod is reported",
			observe: func(o *rolloutObservation) {
				oldest := testDeployerPod(testConfigName+"-1", corev1.PodSucceeded)
				oldest.Name = testConfigName + "-1-deploy-old"
				oldest.CreationTimestamp = metav1.NewTime(time.Unix(1000, 0))
				oldest.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name: "deployment",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						Reason:   "Completed",
						ExitCode: 0,
					}},
				}}
				newest := testDeployerPod(testConfigName+"-1", corev1.PodFailed)
				newest.Name = testConfigName + "-1-deploy-new"
				newest.CreationTimestamp = metav1.NewTime(time.Unix(2000, 0))
				newest.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name: "deployment",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						Reason:   "OOMKilled",
						ExitCode: 137,
					}},
				}}
				// Deliberately out of order: the API does not guarantee a sorted list.
				o.recordState(
					testDeploymentConfig(2, 2, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusFailed))},
					[]corev1.Pod{oldest, newest},
				)
			},
			expectSubstrs:   []string{"deployer=(phase=Failed count=2 terminated=OOMKilled exitCode=137)"},
			unexpectSubstrs: []string{"Completed", "phase=Succeeded"},
		},
		{
			name: "deployer pods created in the same second are broken by name",
			observe: func(o *rolloutObservation) {
				created := metav1.NewTime(time.Unix(1000, 0))
				first := testDeployerPod(testConfigName+"-1", corev1.PodSucceeded)
				first.Name = testConfigName + "-1-deploy-a"
				first.CreationTimestamp = created
				second := testDeployerPod(testConfigName+"-1", corev1.PodFailed)
				second.Name = testConfigName + "-1-deploy-b"
				second.CreationTimestamp = created
				o.recordState(
					testDeploymentConfig(2, 2, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusFailed))},
					[]corev1.Pod{second, first},
				)
			},
			expectSubstrs:   []string{"deployer=(phase=Failed count=2)"},
			unexpectSubstrs: []string{"phase=Succeeded"},
		},
		{
			name: "deployer deletion is reported",
			observe: func(o *rolloutObservation) {
				pod := testDeployerPod(testConfigName+"-1", corev1.PodRunning)
				now := metav1.NewTime(time.Unix(0, 0))
				pod.DeletionTimestamp = &now
				o.recordState(
					testDeploymentConfig(2, 2, 2),
					[]*corev1.ReplicationController{testReplicationController(testConfigName, 1, string(appsv1.DeploymentStatusRunning))},
					[]corev1.Pod{pod},
				)
			},
			expectSubstrs: []string{"deployer=(phase=Running deleting=true)"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			observation := newRolloutObservation(testConfigName, 2)
			test.observe(observation)

			summary := observation.failureSummary(context.DeadlineExceeded)
			for _, expected := range test.expectSubstrs {
				if !strings.Contains(summary, expected) {
					t.Errorf("expected summary to contain %q, got %q", expected, summary)
				}
			}
			for _, unexpected := range test.unexpectSubstrs {
				if strings.Contains(summary, unexpected) {
					t.Errorf("expected summary not to contain %q, got %q", unexpected, summary)
				}
			}
		})
	}
}

func TestCategorizeReadError(t *testing.T) {
	resource := schema.GroupResource{Group: "apps.openshift.io", Resource: "deploymentconfigs"}
	tests := []struct {
		name     string
		err      error
		expected readCategory
	}{
		{name: "no error", err: nil, expected: readOK},
		{name: "not found", err: apierrors.NewNotFound(resource, testConfigName), expected: readNotFound},
		{name: "forbidden", err: apierrors.NewForbidden(resource, testConfigName, fmt.Errorf("nope")), expected: readForbidden},
		{name: "unauthorized", err: apierrors.NewUnauthorized("nope"), expected: readForbidden},
		{name: "request timeout", err: apierrors.NewTimeoutError("too slow", 1), expected: readTimeout},
		{name: "server timeout", err: apierrors.NewServerTimeout(resource, "get", 1), expected: readTimeout},
		{name: "context deadline", err: fmt.Errorf("get failed: %w", context.DeadlineExceeded), expected: readTimeout},
		{name: "internal error", err: apierrors.NewInternalError(fmt.Errorf("boom")), expected: readUnavailable},
		{name: "service unavailable", err: apierrors.NewServiceUnavailable("down"), expected: readUnavailable},
		{name: "too many requests", err: apierrors.NewTooManyRequests("slow down", 1), expected: readUnavailable},
		{name: "unrecognized", err: fmt.Errorf("dial tcp 10.0.0.1:6443: connection refused"), expected: readUnexpectedError},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := categorizeReadError(test.err); got != test.expected {
				t.Errorf("expected category %q, got %q", test.expected, got)
			}
		})
	}
}

// TestFailureSummaryRedactsUnknownValues pins that only known-safe values are repeated:
// free-form API content must never reach the test output.
func TestFailureSummaryRedactsUnknownValues(t *testing.T) {
	const unknownValue = "unexpected-free-form-value-4821"
	configName := "Deployment Simple/" + unknownValue

	pod := testDeployerPod(fmt.Sprintf("%s-1", configName), corev1.PodPhase(unknownValue))
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "deployment",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: unknownValue}},
	}}

	observation := newRolloutObservation(configName, 2)
	observation.recordState(
		testDeploymentConfig(2, 2, 2),
		[]*corev1.ReplicationController{testReplicationController(configName, 1, unknownValue)},
		[]corev1.Pod{pod},
	)
	observation.recordReadFailure(fmt.Errorf("failed to get dc: %s", unknownValue))

	summary := observation.failureSummary(context.DeadlineExceeded)
	if strings.Contains(summary, unknownValue) {
		t.Errorf("expected summary to redact unknown values, got %q", summary)
	}
	for _, expected := range []string{
		"dc/redacted",
		"lastRead=unexpected-error",
		"phase=redacted",
		"deployer=(phase=redacted terminated=redacted exitCode=0)",
	} {
		if !strings.Contains(summary, expected) {
			t.Errorf("expected summary to contain %q, got %q", expected, summary)
		}
	}
}

func TestSanitizeEnumValue(t *testing.T) {
	allowed := sets.NewString("Running", "Failed")
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "allowed value", input: "Running", expected: "Running"},
		{name: "empty", input: "", expected: unsetValue},
		{name: "unknown value", input: "PodInitializing", expected: redactedValue},
		{name: "wrong case", input: "running", expected: redactedValue},
		{name: "multiline", input: "Running\ninjected=abc", expected: redactedValue},
		{name: "long", input: strings.Repeat("Running", 100), expected: redactedValue},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sanitizeEnumValue(test.input, allowed); got != test.expected {
				t.Errorf("expected %q, got %q", test.expected, got)
			}
		})
	}
}

func TestSanitizeObjectName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "valid name", input: "deployment-simple", expected: "deployment-simple"},
		{name: "empty", input: "", expected: unsetValue},
		{name: "uppercase", input: "Deployment-Simple", expected: redactedValue},
		{name: "whitespace", input: "deployment simple", expected: redactedValue},
		{name: "newline injection", input: "deployment\nsimple", expected: redactedValue},
		{name: "too long", input: strings.Repeat("a", maxNameLength+1), expected: redactedValue},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sanitizeObjectName(test.input); got != test.expected {
				t.Errorf("expected %q, got %q", test.expected, got)
			}
		})
	}
}

// TestFailureSummaryIsBounded pins that the emitted line stays small no matter how much
// state the poll loop observed.
func TestFailureSummaryIsBounded(t *testing.T) {
	var rcs []*corev1.ReplicationController
	var pods []corev1.Pod
	// Descending, so that reporting the newest deployments depends on the local sort
	// rather than on the order the caller happened to pass.
	for version := int64(50); version >= 1; version-- {
		rcs = append(rcs, testReplicationController(testConfigName, version, strings.Repeat("phase", 200)))
		deploymentName := fmt.Sprintf("%s-%d", testConfigName, version)
		for copies := 0; copies < 3; copies++ {
			pod := testDeployerPod(deploymentName, corev1.PodPhase(strings.Repeat("phase", 200)))
			pod.Name = fmt.Sprintf("%s-deploy-%d", deploymentName, copies)
			pods = append(pods, pod)
		}
	}

	observation := newRolloutObservation(testConfigName, 2)
	for i := 0; i < 120; i++ {
		observation.recordState(testDeploymentConfig(2, 2, 50), rcs, pods)
	}

	if len(observation.deployments) > maxReportedDeployments {
		t.Errorf("expected at most %d reported deployments, got %d", maxReportedDeployments, len(observation.deployments))
	}
	summary := observation.failureSummary(context.DeadlineExceeded)
	if len(summary) > maxSummaryLength {
		t.Errorf("expected summary of at most %d bytes, got %d: %q", maxSummaryLength, len(summary), summary)
	}
	if !strings.Contains(summary, "deployments=50") {
		t.Errorf("expected summary to report how many deployments were observed, got %q", summary)
	}
	// The most recent deployments are the informative ones.
	if !strings.Contains(summary, "[version=50 phase=redacted deployer=(phase=redacted count=3)]") {
		t.Errorf("expected summary to describe the newest deployment, got %q", summary)
	}
	if strings.Contains(summary, "version=46") {
		t.Errorf("expected summary to drop older deployments, got %q", summary)
	}
}

// TestFailureSummaryIsTruncated pins the length bound itself, with values large enough
// that the bound has to be enforced.
func TestFailureSummaryIsTruncated(t *testing.T) {
	exitCode := int32(math.MinInt32)
	deployment := deploymentObservation{
		version: math.MinInt64,
		phase:   strings.Repeat("x", 100),
		deployer: deployerObservation{
			count:             math.MinInt64,
			phase:             strings.Repeat("y", 100),
			deleting:          true,
			terminationReason: strings.Repeat("z", 100),
			exitCode:          &exitCode,
		},
	}
	observation := &rolloutObservation{
		configName:      testConfigName,
		targetVersion:   math.MinInt64,
		polls:           math.MinInt64,
		successfulReads: math.MinInt64,
		generation:      math.MinInt64,
		lastRead:        readOK,
		deployments:     []deploymentObservation{deployment, deployment, deployment, deployment},
	}

	summary := observation.failureSummary(context.DeadlineExceeded)
	if len(summary) != maxSummaryLength {
		t.Errorf("expected summary to be truncated to %d bytes, got %d: %q", maxSummaryLength, len(summary), summary)
	}
	if !strings.HasSuffix(summary, "...[truncated]") {
		t.Errorf("expected summary to be marked as truncated, got %q", summary)
	}
}

func TestTruncateSummary(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		max      int
		expected string
	}{
		{name: "short enough", input: "abc", max: 3, expected: "abc"},
		{name: "truncated", input: strings.Repeat("a", 30), max: 20, expected: strings.Repeat("a", 6) + "...[truncated]"},
		// "é" is two bytes, so a 21 byte budget leaves a 7 byte prefix that would end
		// mid-rune without the alignment step.
		{name: "does not split a rune", input: strings.Repeat("é", 20), max: 21, expected: strings.Repeat("é", 3) + "...[truncated]"},
		{name: "max below the marker", input: strings.Repeat("a", 30), max: 4, expected: "aaaa"},
		{name: "zero max", input: strings.Repeat("a", 30), max: 0, expected: ""},
		{name: "negative max", input: strings.Repeat("a", 30), max: -1, expected: ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := truncateSummary(test.input, test.max)
			if got != test.expected {
				t.Errorf("expected %q, got %q", test.expected, got)
			}
			if !utf8.ValidString(got) {
				t.Errorf("expected valid UTF-8, got %q", got)
			}
			if test.max >= 0 && len(got) > test.max {
				t.Errorf("expected at most %d bytes, got %d: %q", test.max, len(got), got)
			}
		})
	}
}
