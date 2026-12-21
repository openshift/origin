package operatorloganalyzer

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/openshift/origin/pkg/monitortests/testframework/watchnamespaces"

	"github.com/openshift/origin/pkg/monitor"
	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/monitortestframework"
	"github.com/openshift/origin/pkg/monitortestlibrary/platformidentification"
	"github.com/openshift/origin/pkg/monitortestlibrary/podaccess"
	"github.com/openshift/origin/pkg/monitortestlibrary/utility"
	"github.com/openshift/origin/pkg/test/ginkgo/junitapi"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// podReasonPreempting is the pod status reason the kubelet sets when it preempts
// a pod to admit a critical one. It matches events.PreemptContainer in
// k8s.io/kubernetes/pkg/kubelet/events.
const podReasonPreempting = "Preempting"

type operatorLogAnalyzer struct {
	kubeClient      kubernetes.Interface
	reducedTopology bool
}

var transientContainerLogError = regexp.MustCompile(`(?:container "[^"]+" in pod "[^"]+" (?:is terminated|is not available|is waiting to start - no logs yet|is waiting to start: (?:ContainerCreating|PodInitializing))|container not found \("[^"]+"\))$`)

func InitialAndFinalOperatorLogScraper() monitortestframework.MonitorTest {
	return &operatorLogAnalyzer{}
}

func (w *operatorLogAnalyzer) PrepareCollection(ctx context.Context, adminRESTConfig *rest.Config, recorder monitorapi.RecorderWriter) error {
	return nil
}

// StartCollection takes a first pass over the operator logs. On a control plane
// that cannot keep a quorum through a node reboot, a scrape that fails on a
// transient error is reported as a flake rather than a failure: there the errors
// are a symptom of the recovery under test, not of the operators being scraped.
func (w *operatorLogAnalyzer) StartCollection(ctx context.Context, adminRESTConfig *rest.Config, recorder monitorapi.RecorderWriter) error {
	reducedTopology, _, err := platformidentification.ResolveReducedTopology(ctx, adminRESTConfig)
	if err != nil {
		logrus.Warningf("operator-log-scraper: control plane topology unknown; preserving strict handling: %s", utility.ErrorSummary(err))
	}
	w.reducedTopology = reducedTopology

	w.kubeClient, err = kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return err
	}

	if err := scanAllOperatorPods(ctx, w.kubeClient, w.reducedTopology, newOperatorLogHandler(recorder)); err != nil {
		scrapeErr := sanitizedScrapeError(err)
		if w.reducedTopology && isTransientScrapeError(err) {
			logrus.Infof("operator-log-scraper: transient error on reduced topology during StartCollection, flaking: %s", utility.ErrorSummary(err))
			return &monitortestframework.FlakeError{Err: scrapeErr}
		}
		return scrapeErr
	}

	return nil
}

// isTransientScrapeError classifies errors that are expected during node recovery:
// API server 503s, NotFound for pods being recreated, recovery-time kubelet
// proxy/storage errors, connection refused/reset during kubelet restarts, and
// terminated container errors.
func isTransientScrapeError(err error) bool {
	if err == nil {
		return false
	}

	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		inner := joined.Unwrap()
		if len(inner) == 0 {
			return false
		}
		for _, child := range inner {
			if !isTransientScrapeError(child) {
				return false
			}
		}
		return true
	}

	if apierrors.IsServiceUnavailable(err) || apierrors.IsServerTimeout(err) ||
		apierrors.IsTimeout(err) || apierrors.IsNotFound(err) ||
		apierrors.IsTooManyRequests(err) {
		return true
	}

	if utilnet.IsConnectionRefused(err) || utilnet.IsConnectionReset(err) {
		return true
	}

	msg := err.Error()
	transientSubstrings := []string{
		"connection refused",
		"connect: connection refused",
		"Service Unavailable",
		"the server is currently unable to handle the request",
		"TLS handshake timeout",
		"kubelet was down or unresponsive",
		"Authorization error (user=system:kube-apiserver, verb=get, resource=nodes, subresource=proxy)",
		"storage is (re)initializing",
		"etcdserver: request timed out",
	}
	for _, s := range transientSubstrings {
		if strings.Contains(msg, s) {
			return true
		}
	}
	if transientContainerLogError.MatchString(msg) {
		return true
	}

	return false
}

// sanitizedScrapeError preserves the useful error classification without
// carrying request URLs or other transport details into JUnit output.
func sanitizedScrapeError(err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("unable to scan operator logs: %w", context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("unable to scan operator logs: %w", context.DeadlineExceeded)
	}
	return fmt.Errorf("unable to scan operator logs: %s", utility.ErrorSummary(err))
}

// scanAllOperatorPods feeds every platform operator container log through
// logHandlers. On a reducedTopology cluster, transient errors from pods that are
// still returning after a reboot are collected and returned so the caller can
// report the scrape as a flake instead of silently dropping the failure. A pod
// deleted between the list and its lookup has no log left to read, so it is
// skipped on every topology.
func scanAllOperatorPods(ctx context.Context, kubeClient kubernetes.Interface, reducedTopology bool, logHandlers ...podaccess.LogHandler) error {
	var pods *corev1.PodList
	var lastListErr error
	backoff := wait.Backoff{
		Duration: 1 * time.Second,
		Factor:   2.0,
		Jitter:   0.1,
		Steps:    4,
	}
	listErr := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		var err error
		pods, err = kubeClient.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
		if err != nil {
			lastListErr = err
			if isTransientScrapeError(err) {
				logrus.Infof("operator-log-scraper: transient error listing pods, retrying: %s", utility.ErrorSummary(err))
				return false, nil
			}
			return false, err
		}
		return true, nil
	})
	if listErr != nil {
		if errors.Is(listErr, context.Canceled) || errors.Is(listErr, context.DeadlineExceeded) {
			return fmt.Errorf("couldn't list pods: %w", listErr)
		}
		if lastListErr != nil {
			return fmt.Errorf("couldn't list pods: %w", lastListErr)
		}
		return fmt.Errorf("couldn't list pods: %w", listErr)
	}

	errs := []error{}
	for _, pod := range pods.Items {
		if !strings.HasPrefix(pod.Namespace, "openshift-") {
			continue
		}
		if !strings.Contains(pod.Name, "-operator-") {
			continue
		}
		if pod.Status.Phase == corev1.PodPending || pod.Status.Phase == corev1.PodUnknown {
			continue
		}

		if isPreemptedByKubelet(&pod) {
			logrus.Infof("operator-log-scraper: skipping pods/%s -n %s: pod was preempted by the kubelet", pod.Name, pod.Namespace)
			continue
		}

		for _, container := range pod.Spec.Containers {
			streamer := podaccess.NewOneTimePodStreamer(kubeClient, pod.Namespace, pod.Name, container.Name, logHandlers...)
			if err := streamer.ReadLog(ctx); err != nil {
				if isPodDeletedAfterListing(err, pod.Name) {
					logrus.Warnf("operator-log-scraper: skipping pods/%s -n %s -c %s: pod was deleted after it was listed",
						pod.Name, pod.Namespace, container.Name)
					continue
				}
				if reducedTopology && isTransientScrapeError(err) {
					logrus.Infof("operator-log-scraper: recording transient error reading log for pods/%s -n %s -c %s: %s",
						pod.Name, pod.Namespace, container.Name, utility.ErrorSummary(err))
					errs = append(errs, fmt.Errorf("error reading log for pods/%s -n %s -c %s: %w", pod.Name, pod.Namespace, container.Name, err))
					continue
				}
				errs = append(errs, fmt.Errorf("error reading log for pods/%s -n %s -c %s: %w", pod.Name, pod.Namespace, container.Name, err))
			}
		}
	}

	return errors.Join(errs...)
}

// isPreemptedByKubelet reports whether the kubelet preempted pod to make room for
// a critical pod. This is expected during installation: the first control plane
// node to become ready receives most operators, and the kubelet preempts some of
// them if the kube-apiserver static pod does not fit when it arrives. Their
// controllers replace them, but the preempted pods remain in the API as Failed
// after their containers, and so their logs, have been removed.
//
// Kubelets before 1.38 answered a log request for a removed container with a 200
// and the error text as the body, which hid the missing log. Since
// https://github.com/kubernetes/kubernetes/pull/140154 they answer with a 400.
//
// Pods that failed for any other reason are still scraped, so that a missing log
// from an operator that crashed is reported.
func isPreemptedByKubelet(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodFailed && pod.Status.Reason == podReasonPreempting
}

// isPodDeletedAfterListing reports whether err is ReadLog failing to look up
// podName because the apiserver no longer has that pod. A NotFound from the log
// request, one naming another object, or a 404 that is not an API status does
// not show that the listed pod is gone.
func isPodDeletedAfterListing(err error, podName string) bool {
	var lookupErr *podaccess.PodLookupError
	var status apierrors.APIStatus
	if !errors.As(err, &lookupErr) || !errors.As(lookupErr, &status) ||
		!apierrors.IsNotFound(lookupErr) || apierrors.IsUnexpectedServerError(lookupErr) {
		return false
	}
	// A NotFound status names the resource, not the kind, in its details.
	details := status.Status().Details
	return details != nil && details.Name == podName &&
		schema.GroupResource{Group: details.Group, Resource: details.Kind} == corev1.Resource("pods")
}

// CollectData takes the final pass over the operator logs. This runs after the
// suite has finished, so on a reduced topology it is the pass most likely to
// catch the control plane mid-recovery; see StartCollection for why that flakes
// rather than fails.
func (w *operatorLogAnalyzer) CollectData(ctx context.Context, storageDir string, beginning, end time.Time) (monitorapi.Intervals, []*junitapi.JUnitTestCase, error) {
	localRecorder := monitor.NewRecorder()
	if err := scanAllOperatorPods(ctx, w.kubeClient, w.reducedTopology, newOperatorLogHandlerAfterTime(localRecorder, beginning)); err != nil {
		scrapeErr := sanitizedScrapeError(err)
		if w.reducedTopology && isTransientScrapeError(err) {
			logrus.Infof("operator-log-scraper: transient error on reduced topology during CollectData, flaking: %s", utility.ErrorSummary(err))
			return localRecorder.Intervals(time.Time{}, time.Time{}), nil,
				&monitortestframework.FlakeError{Err: scrapeErr}
		}
		return nil, nil, scrapeErr
	}

	return localRecorder.Intervals(time.Time{}, time.Time{}), nil, nil
}

func (*operatorLogAnalyzer) ConstructComputedIntervals(ctx context.Context, startingIntervals monitorapi.Intervals, recordedResources monitorapi.ResourcesMap, beginning, end time.Time) (monitorapi.Intervals, error) {
	return nil, nil
}

func (*operatorLogAnalyzer) EvaluateTestsFromConstructedIntervals(ctx context.Context, finalIntervals monitorapi.Intervals) ([]*junitapi.JUnitTestCase, error) {
	platformNamespaces, err := watchnamespaces.GetAllPlatformNamespaces()
	if err != nil {
		return nil, err
	}

	ret := []*junitapi.JUnitTestCase{}

	applyFailures := finalIntervals.Filter(func(eventInterval monitorapi.Interval) bool {
		return eventInterval.Message.Reason == monitorapi.ReasonBadOperatorApply
	})

	namespaceToApplyFailures := map[string][]string{}
	for _, applyFailure := range applyFailures {
		namespace := applyFailure.Locator.Keys[monitorapi.LocatorNamespaceKey]
		namespaceToApplyFailures[namespace] = append(namespaceToApplyFailures[namespace], applyFailure.String())
	}

	for _, nsName := range platformNamespaces {
		testName := fmt.Sprintf("operators in in ns/%s should not submit invalid apply statements", nsName)
		nsFailures := namespaceToApplyFailures[nsName]
		if len(nsFailures) > 0 {
			ret = append(ret, &junitapi.JUnitTestCase{
				Name: testName,
				FailureOutput: &junitapi.FailureOutput{
					Output: fmt.Sprintf("found %d invalid applies in the log\n%s", len(nsFailures), strings.Join(nsFailures, "\n")),
				},
			})
			// flake because Stephen will want it that way this week.
			ret = append(ret, &junitapi.JUnitTestCase{
				Name: testName,
			})
		} else {
			ret = append(ret, &junitapi.JUnitTestCase{
				Name: testName,
			})
		}

	}

	return ret, nil
}

func (w *operatorLogAnalyzer) WriteContentToStorage(ctx context.Context, storageDir, timeSuffix string, finalIntervals monitorapi.Intervals, finalResourceState monitorapi.ResourcesMap) error {
	return nil
}

func (*operatorLogAnalyzer) Cleanup(ctx context.Context) error {
	// TODO wire up the start to a context we can kill here
	return nil
}

type operatorLogHandler struct {
	recorder  monitorapi.RecorderWriter
	afterTime *time.Time
}

func newOperatorLogHandler(recorder monitorapi.RecorderWriter) operatorLogHandler {
	return operatorLogHandler{
		recorder: recorder,
	}
}

func newOperatorLogHandlerAfterTime(recorder monitorapi.RecorderWriter, afterTime time.Time) operatorLogHandler {
	return operatorLogHandler{
		recorder:  recorder,
		afterTime: &afterTime,
	}
}

func (g operatorLogHandler) HandleLogLine(logLine podaccess.LogLineContent) {
	if g.afterTime != nil {
		if logLine.Instant.Before(*g.afterTime) {
			return
		}
	}
	switch {
	case strings.Contains(logLine.Line, "attempting to acquire leader lease") &&
		!strings.Contains(logLine.Line, "Degraded"): // need to exclude lines that re-embed the kube-controller-manager log
		g.recorder.AddIntervals(
			monitorapi.NewInterval(monitorapi.SourcePodLog, monitorapi.Info).
				Locator(logLine.Locator).
				Message(monitorapi.NewMessage().
					Reason(monitorapi.LeaseAcquiringStarted).
					HumanMessage(logLine.Line),
				).
				Build(logLine.Instant, logLine.Instant.Add(time.Second)),
		)
	case strings.Contains(logLine.Line, "successfully acquired lease") &&
		!strings.Contains(logLine.Line, "Degraded"): // need to exclude lines that re-embed the kube-controller-manager log
		g.recorder.AddIntervals(
			monitorapi.NewInterval(monitorapi.SourcePodLog, monitorapi.Info).
				Locator(logLine.Locator).
				Message(monitorapi.NewMessage().
					Reason(monitorapi.LeaseAcquired).
					HumanMessage(logLine.Line),
				).
				Build(logLine.Instant, logLine.Instant.Add(time.Second)),
		)
	case strings.Contains(logLine.Line, "unable to ApplyStatus for operator") &&
		strings.Contains(logLine.Line, "is invalid"): // apply failures
		g.recorder.AddIntervals(
			monitorapi.NewInterval(monitorapi.SourcePodLog, monitorapi.Error).
				Locator(logLine.Locator).
				Message(monitorapi.NewMessage().
					Reason(monitorapi.ReasonBadOperatorApply).
					HumanMessage(logLine.Line),
				).
				Build(logLine.Instant, logLine.Instant.Add(time.Second)),
		)
	case strings.Contains(logLine.Line, "unable to Apply for operator") &&
		strings.Contains(logLine.Line, "is invalid"): // apply failures
		g.recorder.AddIntervals(
			monitorapi.NewInterval(monitorapi.SourcePodLog, monitorapi.Error).
				Locator(logLine.Locator).
				Message(monitorapi.NewMessage().
					Reason(monitorapi.ReasonBadOperatorApply).
					HumanMessage(logLine.Line),
				).
				Build(logLine.Instant, logLine.Instant.Add(time.Second)),
		)
	case strings.Contains(logLine.Line, "Removing bootstrap member") || strings.Contains(logLine.Line, "Successfully removed bootstrap member") || strings.Contains(logLine.Line, "Cluster etcd operator bootstrapped successfully"): // ceo removed bootstrap member
		g.recorder.AddIntervals(
			monitorapi.NewInterval(monitorapi.SourcePodLog, monitorapi.Info).
				Locator(logLine.Locator).
				Display().
				Message(monitorapi.NewMessage().
					Reason(monitorapi.ReasonEtcdBootstrap).
					HumanMessage(logLine.Line),
				).
				Build(logLine.Instant, logLine.Instant.Add(time.Second)),
		)
	}

}
