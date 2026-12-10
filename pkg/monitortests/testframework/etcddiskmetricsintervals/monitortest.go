package etcddiskmetricsintervals

import (
	"context"
	"fmt"
	"time"

	routeclient "github.com/openshift/client-go/route/clientset/versioned"
	"github.com/openshift/library-go/test/library/metrics"
	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/monitortestframework"
	"github.com/openshift/origin/pkg/monitortestlibrary/prometheus"
	"github.com/openshift/origin/pkg/test/ginkgo/junitapi"
	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	prometheustypes "github.com/prometheus/common/model"
	"github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// diskMetric is an etcd disk latency p99 with the thresholds of its warning and critical alerts.
type diskMetric struct {
	name        string
	description string
	query       string
	warning     float64
	critical    float64
	// Each threshold has its own interval source so interval-duration-sum reports the time above each one.
	warningSource  monitorapi.IntervalSource
	criticalSource monitorapi.IntervalSource
}

// The thresholds are the ones proposed for the etcdHighFsyncDurations and etcdHighCommitDurations alerts in
// https://github.com/openshift/cluster-etcd-operator/pull/1511, derived from the p95 of fleet telemetry.
// The current alerts fire at 10-20x these values, by which point support reports clusters are already failing,
// while upstream's 10ms/25ms guidance is exceeded routinely by clusters that are working normally.
var diskMetrics = []diskMetric{
	{
		name:           "backend_commit",
		description:    "disk backend commit duration",
		query:          `histogram_quantile(0.99, rate(etcd_disk_backend_commit_duration_seconds_bucket{job=~".*etcd.*"}[5m]))`,
		warning:        0.08,
		critical:       0.10,
		warningSource:  monitorapi.SourceEtcdDiskCommitDuration,
		criticalSource: monitorapi.SourceEtcdDiskCommitDurationCritical,
	},
	{
		name:           "wal_fsync",
		description:    "disk WAL fsync duration",
		query:          `histogram_quantile(0.99, rate(etcd_disk_wal_fsync_duration_seconds_bucket{job=~".*etcd.*"}[5m]))`,
		warning:        0.05,
		critical:       0.07,
		warningSource:  monitorapi.SourceEtcdDiskWalFsyncDuration,
		criticalSource: monitorapi.SourceEtcdDiskWalFsyncDurationCritical,
	},
}

const (
	severityWarning  = "warning"
	severityCritical = "critical"

	// queryStep is the resolution of the range queries.
	queryStep = 30 * time.Second
	// minHighDuration is how long a p99 must stay above a threshold to record an interval. The alerts wait 10m,
	// which hides the stalls that fail requests; a short minimum still skips single-sample spikes.
	minHighDuration = 2 * time.Minute
	// maxSampleGap ends a high period when samples are missing, for example while a member restarts.
	maxSampleGap = 2 * queryStep

	annotationThreshold    monitorapi.AnnotationKey = "duration_threshold"
	annotationPeakDuration monitorapi.AnnotationKey = "peak_duration"
)

type etcdDiskMetricsCollector struct {
	adminRESTConfig *rest.Config
	metrics         []diskMetric
}

func NewEtcdDiskMetricsCollector() monitortestframework.MonitorTest {
	return &etcdDiskMetricsCollector{metrics: diskMetrics}
}

func (w *etcdDiskMetricsCollector) PrepareCollection(ctx context.Context, adminRESTConfig *rest.Config, recorder monitorapi.RecorderWriter) error {
	return nil
}

func (w *etcdDiskMetricsCollector) StartCollection(ctx context.Context, adminRESTConfig *rest.Config, recorder monitorapi.RecorderWriter) error {
	w.adminRESTConfig = adminRESTConfig
	return nil
}

func (w *etcdDiskMetricsCollector) CollectData(ctx context.Context, storageDir string, beginning, end time.Time) (monitorapi.Intervals, []*junitapi.JUnitTestCase, error) {
	const testName = "[Monitor:etcd-disk-metrics-intervals][Jira:\"etcd\"] monitor test etcd-disk-metrics-intervals collection"
	logger := logrus.WithField("MonitorTest", "EtcdDiskMetricsCollector")

	intervals, err := w.buildIntervalsForEtcdDiskMetrics(ctx, w.adminRESTConfig, beginning)
	if err != nil {
		// Thanos queriers may temporarily lose connectivity to Prometheus sidecars after a
		// disruptive operation (e.g. CA rotation) that restarts TLS connections. Treat this
		// as a flake rather than a hard failure so disruptive test suites are not blocked.
		logger.WithError(err).Warn("failed during collection; recording as flake")
		return nil, []*junitapi.JUnitTestCase{
			{
				Name: testName,
				FailureOutput: &junitapi.FailureOutput{
					Output: fmt.Sprintf("failed during collection\n%v", err),
				},
			},
			// second entry with same name = flake pattern
			{Name: testName},
		}, nil
	}

	logger.Infof("collected %d etcd disk metrics intervals", len(intervals))
	return intervals, nil, nil
}

func (w *etcdDiskMetricsCollector) buildIntervalsForEtcdDiskMetrics(ctx context.Context, restConfig *rest.Config, startTime time.Time) ([]monitorapi.Interval, error) {
	logger := logrus.WithField("func", "buildIntervalsForEtcdDiskMetrics")
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	routeClient, err := routeclient.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}

	_, err = kubeClient.CoreV1().Namespaces().Get(ctx, "openshift-monitoring", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return []monitorapi.Interval{}, nil
	} else if err != nil {
		return nil, err
	}

	prometheusClient, err := metrics.NewPrometheusClient(ctx, kubeClient, routeClient)
	if err != nil {
		return nil, err
	}

	if _, err := prometheus.EnsureThanosQueriersConnectedToPromSidecars(ctx, prometheusClient); err != nil {
		return nil, err
	}

	timeRange := prometheusv1.Range{
		Start: startTime,
		End:   time.Now(),
		Step:  queryStep,
	}

	var allIntervals []monitorapi.Interval
	for _, metric := range w.metrics {
		result, warnings, err := prometheusClient.QueryRange(ctx, metric.query, timeRange)
		if err != nil {
			return nil, err
		}
		for _, warning := range warnings {
			logger.Warnf("%s metric query warning: %s", metric.name, warning)
		}
		matrix, ok := result.(prometheustypes.Matrix)
		if !ok {
			logger.WithField("type", result.Type()).Warning("unhandled prometheus value type received")
			continue
		}
		allIntervals = append(allIntervals, intervalsFromMetric(metric, matrix)...)
	}
	return allIntervals, nil
}

// intervalsFromMetric records an interval for each period a member's p99 stayed above the warning or the
// critical threshold for at least minHighDuration. A critical period is also inside a warning period, as the
// warning alert would also be firing.
func intervalsFromMetric(metric diskMetric, matrix prometheustypes.Matrix) []monitorapi.Interval {
	var ret []monitorapi.Interval
	for _, series := range matrix {
		pod := string(series.Metric["pod"])
		locator := monitorapi.NewLocator().PodFromNames(string(series.Metric["namespace"]), pod, "")
		for _, level := range []struct {
			severity  string
			threshold float64
			source    monitorapi.IntervalSource
			level     monitorapi.IntervalLevel
		}{
			{severityWarning, metric.warning, metric.warningSource, monitorapi.Warning},
			{severityCritical, metric.critical, metric.criticalSource, monitorapi.Error},
		} {
			for _, period := range highPeriods(series.Values, level.threshold) {
				ret = append(ret, monitorapi.NewInterval(level.source, level.level).
					Locator(locator).
					Message(monitorapi.NewMessage().
						Reason("HighEtcdDiskDuration").
						HumanMessagef("etcd %s p99 above the %s threshold of %.3fs on pod %s, peak %.3fs",
							metric.description, level.severity, level.threshold, pod, period.peak).
						WithAnnotation(monitorapi.AnnotationSeverity, level.severity).
						WithAnnotation(annotationThreshold, fmt.Sprintf("%.3f", level.threshold)).
						WithAnnotation(annotationPeakDuration, fmt.Sprintf("%.6f", period.peak))).
					Display().
					Build(period.from, period.to))
			}
		}
	}
	return ret
}

type highPeriod struct {
	from, to time.Time
	peak     float64
}

// highPeriods returns the periods where consecutive samples stay above threshold for at least minHighDuration.
func highPeriods(values []prometheustypes.SamplePair, threshold float64) []highPeriod {
	var ret []highPeriod
	var current *highPeriod
	finish := func() {
		if current != nil && current.to.Sub(current.from) >= minHighDuration {
			ret = append(ret, *current)
		}
		current = nil
	}
	for _, sample := range values {
		at, value := sample.Timestamp.Time(), float64(sample.Value)
		if current != nil && at.Sub(current.to) > maxSampleGap {
			finish()
		}
		// NaN, when there were no writes, compares false and ends the period
		if !(value > threshold) {
			finish()
			continue
		}
		if current == nil {
			current = &highPeriod{from: at, to: at, peak: value}
			continue
		}
		current.to = at
		if value > current.peak {
			current.peak = value
		}
	}
	finish()
	return ret
}

func (*etcdDiskMetricsCollector) ConstructComputedIntervals(ctx context.Context, startingIntervals monitorapi.Intervals, recordedResources monitorapi.ResourcesMap, beginning, end time.Time) (monitorapi.Intervals, error) {
	return nil, nil
}

func (w *etcdDiskMetricsCollector) EvaluateTestsFromConstructedIntervals(ctx context.Context, finalIntervals monitorapi.Intervals) ([]*junitapi.JUnitTestCase, error) {
	// This monitor test is purely for data collection, not for generating test cases
	return nil, nil
}

func (*etcdDiskMetricsCollector) WriteContentToStorage(ctx context.Context, storageDir, timeSuffix string, finalIntervals monitorapi.Intervals, finalResourceState monitorapi.ResourcesMap) error {
	return nil
}

func (*etcdDiskMetricsCollector) Cleanup(ctx context.Context) error {
	return nil
}
