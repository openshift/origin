package deployments

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	appsv1 "github.com/openshift/api/apps/v1"
	"github.com/openshift/library-go/pkg/apps/appsutil"
)

// This file carries evidence capture for rollout waits. A poll loop that gives up has
// already discarded everything it saw: transient read failures are swallowed by design,
// and the per-poll view of the rollout is gone by the time the failure trap runs. The
// summary below keeps that view. Everything it emits is derived from reads the poll loop
// already performs, is restricted to a known set of values, and is length bounded, so no
// raw object, log or API error text can reach the test output.

const (
	// maxReportedDeployments bounds how many replication controllers a summary describes.
	maxReportedDeployments = 4
	// maxSummaryLength bounds the single diagnostic line emitted on failure.
	maxSummaryLength = 1024
	// maxNameLength is the longest object name a summary will repeat.
	maxNameLength = 63

	// redactedValue replaces any value that is not in the known-safe set below.
	redactedValue = "redacted"
	// unsetValue marks a value the API reported as empty.
	unsetValue = "none"
)

// readCategory is a safe, bounded label for the outcome of a rollout read. It lets a
// summary distinguish a successful read that found no matching resource from a read
// that failed, without repeating the error returned by the API.
type readCategory string

const (
	readNotAttempted    readCategory = "not-attempted"
	readOK              readCategory = "ok"
	readNotFound        readCategory = "not-found"
	readForbidden       readCategory = "forbidden"
	readTimeout         readCategory = "timeout"
	readUnavailable     readCategory = "server-unavailable"
	readUnexpectedError readCategory = "unexpected-error"
)

// categorizeReadError maps an API read error onto a fixed category. Unrecognized errors
// collapse to readUnexpectedError so their text never reaches the summary.
func categorizeReadError(err error) readCategory {
	switch {
	case err == nil:
		return readOK
	case apierrors.IsNotFound(err):
		return readNotFound
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return readForbidden
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.Is(err, context.DeadlineExceeded):
		return readTimeout
	case apierrors.IsTooManyRequests(err), apierrors.IsServiceUnavailable(err), apierrors.IsInternalError(err):
		return readUnavailable
	default:
		return readUnexpectedError
	}
}

var (
	knownDeploymentPhases = sets.NewString(
		string(appsv1.DeploymentStatusNew),
		string(appsv1.DeploymentStatusPending),
		string(appsv1.DeploymentStatusRunning),
		string(appsv1.DeploymentStatusComplete),
		string(appsv1.DeploymentStatusFailed),
	)
	knownPodPhases = sets.NewString(
		string(corev1.PodPending),
		string(corev1.PodRunning),
		string(corev1.PodSucceeded),
		string(corev1.PodFailed),
		string(corev1.PodUnknown),
	)
	// knownTerminationReasons lists the container termination reasons the kubelet
	// reports for a deployer pod. The field is free-form, so anything else is redacted.
	knownTerminationReasons = sets.NewString(
		"Completed",
		"ContainerCannotRun",
		"ContainerStatusUnknown",
		"DeadlineExceeded",
		"Error",
		"OOMKilled",
		"StartError",
	)
)

func sanitizeEnumValue(value string, allowed sets.String) string {
	switch {
	case value == "":
		return unsetValue
	case allowed.Has(value):
		return value
	default:
		return redactedValue
	}
}

// sanitizeObjectName repeats an object name only when it looks like the lowercase DNS
// name the API server guarantees; anything else is redacted rather than truncated, so
// unexpected content cannot be spliced into the summary.
func sanitizeObjectName(name string) string {
	if name == "" {
		return unsetValue
	}
	if len(name) > maxNameLength {
		return redactedValue
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
		default:
			return redactedValue
		}
	}
	return name
}

// truncateSummary bounds a summary to max bytes without splitting a rune.
func truncateSummary(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const ellipsis = "...[truncated]"
	cut := max - len(ellipsis)
	suffix := ellipsis
	if cut < 0 {
		// Not even the marker fits; a bare prefix is the only bounded answer.
		cut = max
		suffix = ""
	}
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

// deployerObservation is the sanitized lifecycle state of a deployment's deployer pod.
type deployerObservation struct {
	count             int
	phase             string
	deleting          bool
	terminationReason string
	exitCode          *int32
}

func (d deployerObservation) String() string {
	if d.count == 0 {
		return "deployer=absent"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "deployer=(phase=%s", d.phase)
	if d.count > 1 {
		fmt.Fprintf(&b, " count=%d", d.count)
	}
	if d.deleting {
		b.WriteString(" deleting=true")
	}
	if d.terminationReason != "" {
		fmt.Fprintf(&b, " terminated=%s", d.terminationReason)
	}
	if d.exitCode != nil {
		fmt.Fprintf(&b, " exitCode=%d", *d.exitCode)
	}
	b.WriteString(")")
	return b.String()
}

// summarizeDeployers reduces the deployer pods of a single deployment to one sanitized
// record describing the most recently created pod.
func summarizeDeployers(pods []*corev1.Pod) deployerObservation {
	observation := deployerObservation{count: len(pods)}
	if len(pods) == 0 {
		return observation
	}

	// Creation timestamps have one second resolution and two deployers for the same
	// deployment are often created within the same second, so break ties by name
	// rather than depending on the order the API returned.
	newest := pods[0]
	for _, pod := range pods[1:] {
		switch {
		case pod.CreationTimestamp.After(newest.CreationTimestamp.Time):
			newest = pod
		case pod.CreationTimestamp.Equal(&newest.CreationTimestamp) && pod.Name > newest.Name:
			newest = pod
		}
	}

	observation.phase = sanitizeEnumValue(string(newest.Status.Phase), knownPodPhases)
	observation.deleting = newest.DeletionTimestamp != nil
	for i := range newest.Status.ContainerStatuses {
		terminated := newest.Status.ContainerStatuses[i].State.Terminated
		if terminated == nil {
			continue
		}
		observation.terminationReason = sanitizeEnumValue(terminated.Reason, knownTerminationReasons)
		exitCode := terminated.ExitCode
		observation.exitCode = &exitCode
		break
	}
	return observation
}

// deploymentObservation is the sanitized state of one replication controller owned by
// the deployment config under test.
type deploymentObservation struct {
	version  int64
	phase    string
	deployer deployerObservation
}

// rolloutObservation accumulates the state a rollout poll loop saw, so a wait failure
// can be explained after the fact. State from the last successful read is preserved when
// later reads fail, because that read is usually the informative one.
type rolloutObservation struct {
	configName    string
	targetVersion int64

	polls           int
	successfulReads int
	failedReads     int
	lastRead        readCategory

	configFound        bool
	generation         int64
	observedGeneration int64
	latestVersion      int64
	deploymentCount    int
	deployments        []deploymentObservation
}

func newRolloutObservation(configName string, targetVersion int64) *rolloutObservation {
	return &rolloutObservation{
		configName:    configName,
		targetVersion: targetVersion,
		lastRead:      readNotAttempted,
	}
}

// recordReadFailure categorizes a failed read and keeps the last observed rollout state.
func (o *rolloutObservation) recordReadFailure(err error) {
	o.polls++
	o.failedReads++
	o.lastRead = categorizeReadError(err)
}

// recordState records the rollout state from a successful read. Only replication
// controllers owned by the deployment config under test are considered, and only the
// most recent maxReportedDeployments of them are kept.
func (o *rolloutObservation) recordState(config *appsv1.DeploymentConfig, rcs []*corev1.ReplicationController, pods []corev1.Pod) {
	o.polls++
	o.successfulReads++
	o.lastRead = readOK

	o.configFound = config != nil
	o.generation, o.observedGeneration, o.latestVersion = 0, 0, 0
	if config != nil {
		o.generation = config.Generation
		o.observedGeneration = config.Status.ObservedGeneration
		o.latestVersion = config.Status.LatestVersion
	}

	deployers, _ := deploymentPods(pods)

	// Keep the diagnostics scoped to the fixture under test.
	owned := make([]*corev1.ReplicationController, 0, len(rcs))
	for _, rc := range rcs {
		if appsutil.DeploymentConfigNameFor(rc) != o.configName {
			continue
		}
		owned = append(owned, rc)
	}
	o.deploymentCount = len(owned)

	sort.Sort(appsutil.ByLatestVersionAsc(owned))
	if len(owned) > maxReportedDeployments {
		owned = owned[len(owned)-maxReportedDeployments:]
	}
	observations := make([]deploymentObservation, 0, len(owned))
	for _, rc := range owned {
		observations = append(observations, deploymentObservation{
			version:  appsutil.DeploymentVersionFor(rc),
			phase:    sanitizeEnumValue(string(appsutil.DeploymentStatusFor(rc)), knownDeploymentPhases),
			deployer: summarizeDeployers(deployers[rc.Name]),
		})
	}
	o.deployments = observations
}

// failureSummary returns a bounded, sanitized one-line description of the last observed
// rollout state, and returns an empty string when the wait succeeded so that passing
// runs stay silent.
func (o *rolloutObservation) failureSummary(waitErr error) string {
	if waitErr == nil {
		return ""
	}

	var b strings.Builder
	fmt.Fprintf(&b, "rollout diagnostics: dc/%s never reached deployment version %d:",
		sanitizeObjectName(o.configName), o.targetVersion)
	fmt.Fprintf(&b, " polls=%d okReads=%d failedReads=%d lastRead=%s",
		o.polls, o.successfulReads, o.failedReads, o.lastRead)
	if o.successfulReads == 0 {
		b.WriteString(" lastObservedState=none")
		return truncateSummary(b.String(), maxSummaryLength)
	}

	fmt.Fprintf(&b, " lastObserved(configFound=%t generation=%d observedGeneration=%d latestVersion=%d deployments=%d)",
		o.configFound, o.generation, o.observedGeneration, o.latestVersion, o.deploymentCount)
	for _, deployment := range o.deployments {
		fmt.Fprintf(&b, " [version=%d phase=%s %s]", deployment.version, deployment.phase, deployment.deployer)
	}
	return truncateSummary(b.String(), maxSummaryLength)
}
